package control

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Durable operation record: the on-disk side of the idempotency contract in
// docs/adr/0003-write-operations-are-durable-and-classified.md. It is a
// file-based store (no database dependency, no change to the upload journal
// or its disk format) whose single writer is the resident Core.
//
// Lifecycle:
//
//	intent -> started -> completed
//	                        \-> reconciliation_required  (outcome unknown)
//	absent  (provably no remote effect; retriable with the same id)
//
// Records are replaced atomically (temp file + fsync + rename + dir fsync),
// and terminal records are never edited in place; a same-id retry replays the
// recorded result instead of calling the remote side again.

const (
	operationRecordSchema    = 1
	operationRecordMaxBytes  = 256 << 10
	operationRecordRetention = 7 * 24 * time.Hour
	operationRecordMaxCount  = 100_000
)

// Operation record states.
const (
	OperationStateIntent                 = "intent"
	OperationStateStarted                = "started"
	OperationStateCompleted              = "completed"
	OperationStateAbsent                 = "absent"
	OperationStateReconciliationRequired = "reconciliation_required"
	OperationStateAbandoned              = "abandoned"
)

var (
	// ErrOperationConflict reports a retry that reused an operation id with a
	// different request fingerprint.
	ErrOperationConflict = errors.New("control: operation id reused with a different request")
	// ErrOperationInProgress reports that the same operation is currently
	// executing, so a second remote write must not start.
	ErrOperationInProgress = errors.New("control: operation is already in progress")
	// ErrOperationUnknown reports a recorded outcome that may or may not have
	// taken effect remotely.
	ErrOperationUnknown = errors.New("control: operation outcome is unknown")
	// ErrOperationNotFound reports an unknown operation id on a query.
	ErrOperationNotFound = errors.New("control: operation not found")
)

var operationIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// OperationRecord is one durable write attempt.
type OperationRecord struct {
	Schema         int              `json:"schema"`
	OperationID    string           `json:"operation_id"`
	Fingerprint    string           `json:"fingerprint"`
	Mount          string           `json:"mount,omitempty"`
	Path           string           `json:"path,omitempty"`
	Kind           string           `json:"kind"`
	Intent         json.RawMessage  `json:"intent,omitempty"`
	State          string           `json:"state"`
	AttemptStarted bool             `json:"attempt_started"`
	CreatedAt      time.Time        `json:"created_at"`
	StartedAt      time.Time        `json:"started_at,omitempty"`
	CompletedAt    time.Time        `json:"completed_at,omitempty"`
	Result         *OperationResult `json:"result,omitempty"`
	Error          *OperationError  `json:"error,omitempty"`
}

// OperationResult is a recorded terminal success or definite failure.
type OperationResult struct {
	Status     string          `json:"status"`
	Code       string          `json:"code,omitempty"`
	HTTPStatus int             `json:"http_status,omitempty"`
	Response   json.RawMessage `json:"response,omitempty"`
}

// OperationError describes an unknown outcome that needs reconciliation.
type OperationError struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// Terminal reports whether the record will not change again without an
// explicit operator action.
func (r *OperationRecord) Terminal() bool {
	switch r.State {
	case OperationStateCompleted, OperationStateAbsent, OperationStateAbandoned:
		return true
	}
	return false
}

// NeedsAttention reports whether the record still needs recovery or
// reconciliation. It is the source of truth for pending listings and counts;
// reconciliation_required is included because an operator must act on it.
func (r *OperationRecord) NeedsAttention() bool {
	switch r.State {
	case OperationStateIntent, OperationStateStarted, OperationStateReconciliationRequired:
		return true
	}
	return false
}

// Replayable reports whether a retry can return the recorded result without a
// remote write.
func (r *OperationRecord) Replayable() bool {
	return r.State == OperationStateCompleted && r.Result != nil
}

// OperationStore is the file-backed operation record store. The zero value is
// not usable; call OpenOperationStore.
type OperationStore struct {
	dir string
	now func() time.Time
}

// OpenOperationStore creates the record directory when needed, validates its
// contents and runs retention cleanup. A directory that already contains
// unsupported or corrupt records fails the open: the Core must not serve
// writes with a store it cannot trust.
func OpenOperationStore(dir string) (*OperationStore, error) {
	return newOperationStore(dir, time.Now)
}

func newOperationStore(dir string, now func() time.Time) (*OperationStore, error) {
	if dir == "" {
		return nil, errors.New("control: operation store directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("control: create operation store: %w", err)
	}
	store := &OperationStore{dir: dir, now: now}
	if err := store.cleanup(); err != nil {
		return nil, err
	}
	return store, nil
}

// Dir returns the record directory.
func (s *OperationStore) Dir() string { return s.dir }

// OperationFingerprint canonicalizes a mutation request into the fingerprint
// that guards id reuse. Callers pass the method/kind, mount, path and any
// arguments that change the remote effect.
func OperationFingerprint(parts ...string) string {
	sum := sha256.New()
	for _, part := range parts {
		_, _ = sum.Write([]byte(part))
		_, _ = sum.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(sum.Sum(nil))
}

// Load reads the record for id. A missing record returns (nil, nil).
func (s *OperationStore) Load(id string) (*OperationRecord, error) {
	if !operationIDPattern.MatchString(id) {
		return nil, fmt.Errorf("control: invalid operation id %q", id)
	}
	data, err := os.ReadFile(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("control: read operation %s: %w", id, err)
	}
	rec := &OperationRecord{}
	if err := json.Unmarshal(data, rec); err != nil {
		return nil, fmt.Errorf("control: decode operation %s: %w", id, err)
	}
	if rec.Schema != operationRecordSchema {
		return nil, fmt.Errorf("control: operation %s uses unsupported schema %d", id, rec.Schema)
	}
	if rec.OperationID != id {
		return nil, fmt.Errorf("control: operation %s records id %q", id, rec.OperationID)
	}
	return rec, nil
}

// Begin claims id for the given fingerprint and intent. It returns the
// existing record unchanged when a completed attempt can be replayed, and an
// error when the id is in conflict, in flight or awaiting reconciliation.
func (s *OperationStore) Begin(id, fingerprint string, intent OperationRecord) (*OperationRecord, error) {
	rec, err := s.Load(id)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		if rec.Fingerprint != fingerprint {
			return nil, ErrOperationConflict
		}
		switch rec.State {
		case OperationStateCompleted:
			return rec, nil
		case OperationStateStarted:
			return nil, ErrOperationInProgress
		case OperationStateReconciliationRequired, OperationStateAbandoned:
			// An abandoned record was explicitly given up on; a retry must not
			// execute the remote write and must not silently become a new
			// attempt under the same id.
			return nil, ErrOperationUnknown
		case OperationStateIntent, OperationStateAbsent:
			// A crash before the remote call (intent) or a provably absent
			// attempt may be retried with the same id; re-claim it.
		default:
			return nil, fmt.Errorf("control: operation %s has unknown state %q", id, rec.State)
		}
	}
	intent.Schema = operationRecordSchema
	intent.OperationID = id
	intent.Fingerprint = fingerprint
	intent.State = OperationStateIntent
	intent.AttemptStarted = false
	intent.Result = nil
	intent.Error = nil
	intent.CompletedAt = time.Time{}
	if intent.CreatedAt.IsZero() {
		intent.CreatedAt = s.now()
	}
	if err := s.write(&intent); err != nil {
		return nil, err
	}
	return &intent, nil
}

// MarkStarted records that the remote call is about to start. A crash before
// this marker is written is classifiable as absent; a crash after it needs
// postcondition evidence.
func (s *OperationStore) MarkStarted(rec *OperationRecord) error {
	if rec.AttemptStarted {
		return nil
	}
	rec.AttemptStarted = true
	rec.State = OperationStateStarted
	rec.StartedAt = s.now()
	return s.write(rec)
}

// Complete records a terminal success or definite failure.
func (s *OperationStore) Complete(rec *OperationRecord, result OperationResult) error {
	if rec.State == OperationStateCompleted {
		return nil
	}
	rec.State = OperationStateCompleted
	rec.Result = &result
	rec.Error = nil
	rec.CompletedAt = s.now()
	return s.write(rec)
}

// MarkAbsent records a provably effect-free attempt so a retry with the same
// id may execute again. It is used for intents that never reached the remote.
func (s *OperationStore) MarkAbsent(rec *OperationRecord) error {
	rec.State = OperationStateAbsent
	rec.CompletedAt = s.now()
	rec.Result = nil
	rec.Error = nil
	return s.write(rec)
}

// MarkUnknown records an outcome that cannot be proven either way. The record
// becomes visible for reconciliation and is never retried automatically.
func (s *OperationStore) MarkUnknown(rec *OperationRecord, code, message string) error {
	rec.State = OperationStateReconciliationRequired
	rec.CompletedAt = s.now()
	rec.Result = nil
	rec.Error = &OperationError{Code: code, Message: message}
	return s.write(rec)
}

// Abandon moves a reconciliation_required record to the terminal abandoned
// state after an explicit operator decision. It never applies to records that
// are still retryable (absent), settled (completed) or unfinished, so an
// accidental call cannot discard a usable recovery path.
func (s *OperationStore) Abandon(rec *OperationRecord, code, message string) error {
	if rec.State != OperationStateReconciliationRequired {
		return fmt.Errorf("control: operation %s is %q, not reconciliation_required", rec.OperationID, rec.State)
	}
	if code == "" {
		code = "forgotten_by_operator"
	}
	rec.State = OperationStateAbandoned
	rec.CompletedAt = s.now()
	rec.Result = nil
	rec.Error = &OperationError{Code: code, Message: message}
	return s.write(rec)
}

// List returns records matching filter (nil means all), ordered by creation
// time. It is intended for read-only status and query surfaces.
func (s *OperationStore) List(filter func(*OperationRecord) bool) ([]*OperationRecord, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("control: list operations: %w", err)
	}
	var records []*OperationRecord
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		rec, err := s.Load(id)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			continue
		}
		if filter != nil && !filter(rec) {
			continue
		}
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].CreatedAt.Before(records[j].CreatedAt)
	})
	return records, nil
}

// Pending returns the records that still need recovery or reconciliation.
func (s *OperationStore) Pending() ([]*OperationRecord, error) {
	return s.List(func(rec *OperationRecord) bool {
		return rec.NeedsAttention()
	})
}

func (s *OperationStore) path(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// write persists rec atomically: a same-directory temp file (0600) is fsynced,
// renamed over the final name, and the directory entry is fsynced.
func (s *OperationStore) write(rec *OperationRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("control: encode operation %s: %w", rec.OperationID, err)
	}
	if len(data) > operationRecordMaxBytes {
		return fmt.Errorf("control: operation %s record exceeds %d bytes", rec.OperationID, operationRecordMaxBytes)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("control: operation temp suffix: %w", err)
	}
	tmp := fmt.Sprintf(".%s.json.tmp-%s", rec.OperationID, hex.EncodeToString(suffix[:]))
	tmpPath := filepath.Join(s.dir, tmp)
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("control: create operation temp file: %w", err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("control: write operation %s: %w", rec.OperationID, err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("control: fsync operation %s: %w", rec.OperationID, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("control: close operation %s: %w", rec.OperationID, err)
	}
	if err := os.Rename(tmpPath, s.path(rec.OperationID)); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("control: commit operation %s: %w", rec.OperationID, err)
	}
	if err := syncDir(s.dir); err != nil {
		return fmt.Errorf("control: fsync operation directory: %w", err)
	}
	return nil
}

// cleanup drops old completed records. Unknown, absent and unfinished records
// are never removed automatically.
func (s *OperationStore) cleanup() error {
	records, err := s.List(nil)
	if err != nil {
		return err
	}
	cutoff := s.now().Add(-operationRecordRetention)
	var completed []*OperationRecord
	for _, rec := range records {
		if rec.State == OperationStateCompleted && rec.CompletedAt.Before(cutoff) {
			if err := os.Remove(s.path(rec.OperationID)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("control: remove expired operation %s: %w", rec.OperationID, err)
			}
			continue
		}
		if rec.State == OperationStateCompleted {
			completed = append(completed, rec)
		}
	}
	if len(records) <= operationRecordMaxCount {
		return nil
	}
	sort.Slice(completed, func(i, j int) bool {
		return completed[i].CompletedAt.Before(completed[j].CompletedAt)
	})
	excess := len(records) - operationRecordMaxCount
	for _, rec := range completed {
		if excess <= 0 {
			break
		}
		if err := os.Remove(s.path(rec.OperationID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("control: prune operation %s: %w", rec.OperationID, err)
		}
		excess--
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
