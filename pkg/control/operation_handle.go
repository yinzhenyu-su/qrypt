package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/util"
)

const (
	// OperationHandleSchema is the on-disk schema for operation handles.
	OperationHandleSchema = 1
	// operationHandleMaxBytes bounds a single handle record. The record stores
	// a request summary and aggregate progress, never item detail or content.
	operationHandleMaxBytes = 1 << 20
	// operationHandleRetention is how long a terminal handle stays queryable.
	// (variable so tests can shorten it)
	// operationHandleMaxTerminal bounds the number of retained terminal
	// handles. The oldest terminal records are pruned first.
)

var (
	operationHandleRetention   = 7 * 24 * time.Hour
	operationHandleMaxTerminal = 10_000
)

// OperationHandleState is the lifecycle state of one long operation.
type OperationHandleState string

const (
	OperationHandleQueued      OperationHandleState = "queued"
	OperationHandleRunning     OperationHandleState = "running"
	OperationHandleCanceling   OperationHandleState = "canceling"
	OperationHandleSucceeded   OperationHandleState = "succeeded"
	OperationHandlePartialFail OperationHandleState = "partial_failed"
	OperationHandleFailed      OperationHandleState = "failed"
	OperationHandleCanceled    OperationHandleState = "canceled"
	OperationHandleInterrupted OperationHandleState = "interrupted"
)

// Terminal reports whether the state is final. interrupted is deliberately not
// terminal: it stays visible until an operator or a resume path settles it.
func (s OperationHandleState) Terminal() bool {
	switch s {
	case OperationHandleSucceeded, OperationHandlePartialFail, OperationHandleFailed, OperationHandleCanceled:
		return true
	}
	return false
}

// Pending reports whether the state still expects execution to make progress.
func (s OperationHandleState) Pending() bool {
	switch s {
	case OperationHandleQueued, OperationHandleRunning, OperationHandleCanceling:
		return true
	}
	return false
}

// Valid reports whether the state is one a handle may persist.
func (s OperationHandleState) Valid() bool {
	switch s {
	case OperationHandleQueued, OperationHandleRunning, OperationHandleCanceling,
		OperationHandleSucceeded, OperationHandlePartialFail, OperationHandleFailed,
		OperationHandleCanceled, OperationHandleInterrupted:
		return true
	}
	return false
}

// OperationProgress is the aggregate progress of a long operation. Per-item
// detail stays in the task journal; the handle stores only counts and a coarse
// cursor so it remains small and cheap to stream.
type OperationProgress struct {
	ItemsTotal  int    `json:"items_total,omitempty"`
	ItemsDone   int    `json:"items_done,omitempty"`
	ItemsFailed int    `json:"items_failed,omitempty"`
	BytesTotal  int64  `json:"bytes_total,omitempty"`
	BytesDone   int64  `json:"bytes_done,omitempty"`
	CurrentPath string `json:"current_path,omitempty"`
	Phase       string `json:"phase,omitempty"`
}

// OperationHandleResult summarizes the terminal outcome without item detail.
type OperationHandleResult struct {
	Status         string `json:"status"`
	Code           string `json:"code,omitempty"`
	Message        string `json:"message,omitempty"`
	Succeeded      int    `json:"succeeded,omitempty"`
	Failed         int    `json:"failed,omitempty"`
	Canceled       int    `json:"canceled,omitempty"`
	DetailsExpired bool   `json:"details_expired,omitempty"`
	// Data carries operation-specific payload, for example the sync Result.
	Data json.RawMessage `json:"data,omitempty"`
}

// OperationHandleError is a stable code plus a readable message.
type OperationHandleError struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// OperationHandle is the durable client-facing record of one long operation.
type OperationHandle struct {
	Schema      int                    `json:"schema"`
	OperationID string                 `json:"operation_id"`
	Kind        string                 `json:"kind"`
	Fingerprint string                 `json:"fingerprint"`
	Request     json.RawMessage        `json:"request,omitempty"`
	State       OperationHandleState   `json:"state"`
	Revision    uint64                 `json:"revision"`
	CreatedAt   time.Time              `json:"created_at"`
	StartedAt   *time.Time             `json:"started_at,omitempty"`
	UpdatedAt   time.Time              `json:"updated_at"`
	FinishedAt  *time.Time             `json:"finished_at,omitempty"`
	Progress    OperationProgress      `json:"progress"`
	TaskIDs     []string               `json:"task_ids,omitempty"`
	SessionKey  string                 `json:"session_key,omitempty"`
	Result      *OperationHandleResult `json:"result,omitempty"`
	Error       *OperationHandleError  `json:"error,omitempty"`
}

// OperationHandleStore persists handles under one directory. Each record is a
// standalone file so a corrupt record can be quarantined without losing the
// rest of the store.
type OperationHandleStore struct {
	dir string
	now func() time.Time

	// mu serializes record I/O. On Windows a read that overlaps a
	// replace-rename of the same file fails with a sharing violation, so a
	// hot waiter polling Load while the watcher Updates must not race the
	// rename.
	mu       sync.Mutex
	warnings []string
}

// OpenOperationHandleStore creates the handle directory when needed and runs
// terminal retention cleanup.
func OpenOperationHandleStore(dir string) (*OperationHandleStore, error) {
	return newOperationHandleStore(dir, time.Now)
}

func newOperationHandleStore(dir string, now func() time.Time) (*OperationHandleStore, error) {
	if dir == "" {
		return nil, errors.New("control: operation handle store directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("control: create operation handle store: %w", err)
	}
	store := &OperationHandleStore{dir: dir, now: now}
	if err := store.Cleanup(); err != nil {
		return nil, err
	}
	return store, nil
}

// Dir returns the handle directory.
func (s *OperationHandleStore) Dir() string { return s.dir }

// Warnings reports records that were quarantined while loading. The store
// keeps serving; callers surface these through status or logs.
func (s *OperationHandleStore) Warnings() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.warnings))
	copy(out, s.warnings)
	return out
}

// Load reads the handle for id. A missing handle returns (nil, nil).
func (s *OperationHandleStore) Load(id string) (*OperationHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(id)
}

// load is Load without the store lock; callers already hold s.mu.
func (s *OperationHandleStore) load(id string) (*OperationHandle, error) {
	if !operationIDPattern.MatchString(id) {
		return nil, fmt.Errorf("control: invalid operation id %q", id)
	}
	data, err := os.ReadFile(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("control: read operation handle %s: %w", id, err)
	}
	return decodeOperationHandle(data, id)
}

func decodeOperationHandle(data []byte, id string) (*OperationHandle, error) {
	h := &OperationHandle{}
	if err := json.Unmarshal(data, h); err != nil {
		return nil, fmt.Errorf("control: decode operation handle %s: %w", id, err)
	}
	if h.Schema != OperationHandleSchema {
		return nil, fmt.Errorf("control: operation handle %s uses unsupported schema %d", id, h.Schema)
	}
	if h.OperationID != id {
		return nil, fmt.Errorf("control: operation handle %s records id %q", id, h.OperationID)
	}
	if !h.State.Valid() {
		return nil, fmt.Errorf("control: operation handle %s has invalid state %q", id, h.State)
	}
	return h, nil
}

// CreateOrLoad claims id for fingerprint. When a record already exists with the
// same fingerprint it is returned with replayed=true and is not modified; a
// different fingerprint is a conflict. The caller persists the request before
// execution starts.
func (s *OperationHandleStore) CreateOrLoad(id, fingerprint string, build func() (OperationHandle, error)) (*OperationHandle, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !operationIDPattern.MatchString(id) {
		return nil, false, fmt.Errorf("control: invalid operation id %q", id)
	}
	if strings.TrimSpace(fingerprint) == "" {
		return nil, false, errors.New("control: operation fingerprint is empty")
	}
	existing, err := s.load(id)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		if existing.Fingerprint != fingerprint {
			return nil, false, ErrOperationConflict
		}
		return existing, true, nil
	}
	handle, err := build()
	if err != nil {
		return nil, false, err
	}
	handle.Schema = OperationHandleSchema
	handle.OperationID = id
	handle.Fingerprint = fingerprint
	if handle.State == "" {
		handle.State = OperationHandleQueued
	}
	if !handle.State.Valid() {
		return nil, false, fmt.Errorf("control: invalid initial handle state %q", handle.State)
	}
	now := s.now().UTC()
	handle.Revision = 1
	handle.CreatedAt = now
	handle.UpdatedAt = now
	if err := s.writeLocked(&handle); err != nil {
		return nil, false, err
	}
	return &handle, false, nil
}

// Update persists a changed handle and bumps its revision. Callers mutate a
// snapshot; the revision is the event sequence clients resume from.
func (s *OperationHandleStore) Update(handle *OperationHandle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if handle == nil {
		return errors.New("control: nil operation handle")
	}
	if !operationIDPattern.MatchString(handle.OperationID) {
		return fmt.Errorf("control: invalid operation id %q", handle.OperationID)
	}
	if !handle.State.Valid() {
		return fmt.Errorf("control: invalid operation handle state %q", handle.State)
	}
	handle.Revision++
	handle.UpdatedAt = s.now().UTC()
	if handle.State.Terminal() || handle.State == OperationHandleInterrupted {
		if handle.FinishedAt == nil {
			finished := handle.UpdatedAt
			handle.FinishedAt = &finished
		}
	}
	return s.writeLocked(handle)
}

// List returns handles matching filter, newest first. A nil filter matches
// every handle.
func (s *OperationHandleStore) List(filter func(*OperationHandle) bool) ([]*OperationHandle, error) {
	s.mu.Lock()
	handles, err := s.loadAllLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]*OperationHandle, 0, len(handles))
	for _, handle := range handles {
		if filter == nil || filter(handle) {
			out = append(out, handle)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].OperationID > out[j].OperationID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// Pending returns handles that still expect work.
func (s *OperationHandleStore) Pending() ([]*OperationHandle, error) {
	return s.List(func(h *OperationHandle) bool { return h.State.Pending() })
}

// Cleanup prunes terminal handles past retention and beyond the terminal count
// cap. Non-terminal and interrupted handles are never pruned.
func (s *OperationHandleStore) Cleanup() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	handles, err := s.loadAllLocked()
	if err != nil {
		return err
	}
	now := s.now()
	var terminal []*OperationHandle
	for _, handle := range handles {
		if handle.State.Terminal() {
			terminal = append(terminal, handle)
		}
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].UpdatedAt.After(terminal[j].UpdatedAt)
	})
	remove := make(map[string]bool)
	for i, handle := range terminal {
		if i >= operationHandleMaxTerminal || now.Sub(handle.UpdatedAt) > operationHandleRetention {
			remove[handle.OperationID] = true
		}
	}
	for id := range remove {
		if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("control: prune operation handle %s: %w", id, err)
		}
	}
	if len(remove) > 0 {
		_ = util.SyncDir(s.dir)
	}
	return nil
}

func (s *OperationHandleStore) loadAllLocked() ([]*OperationHandle, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("control: read operation handle store: %w", err)
	}
	out := make([]*OperationHandle, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if !operationIDPattern.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("control: read operation handle %s: %w", id, err)
		}
		handle, err := decodeOperationHandle(data, id)
		if err != nil {
			s.quarantine(name)
			continue
		}
		out = append(out, handle)
	}
	return out, nil
}

func (s *OperationHandleStore) quarantine(name string) {
	target := filepath.Join(s.dir, "quarantine")
	if err := os.MkdirAll(target, 0o700); err != nil {
		s.warnings = append(s.warnings, fmt.Sprintf("%s: cannot quarantine: %v", name, err))
		return
	}
	dest := filepath.Join(target, fmt.Sprintf("%s.%d", name, s.now().UnixNano()))
	if err := os.Rename(filepath.Join(s.dir, name), dest); err != nil {
		s.warnings = append(s.warnings, fmt.Sprintf("%s: cannot quarantine: %v", name, err))
		return
	}
	s.warnings = append(s.warnings, fmt.Sprintf("%s: corrupt record quarantined", name))
}

func (s *OperationHandleStore) path(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// write persists handle for callers that do not already hold s.mu.
func (s *OperationHandleStore) write(handle *OperationHandle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(handle)
}

func (s *OperationHandleStore) writeLocked(handle *OperationHandle) error {
	data, err := json.Marshal(handle)
	if err != nil {
		return fmt.Errorf("control: encode operation handle %s: %w", handle.OperationID, err)
	}
	if len(data) > operationHandleMaxBytes {
		return fmt.Errorf("control: operation handle %s is %d bytes, over the %d byte limit", handle.OperationID, len(data), operationHandleMaxBytes)
	}
	tmp, err := os.CreateTemp(s.dir, handle.OperationID+".*.tmp")
	if err != nil {
		return fmt.Errorf("control: create operation handle temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("control: write operation handle %s: %w", handle.OperationID, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("control: sync operation handle %s: %w", handle.OperationID, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("control: close operation handle %s: %w", handle.OperationID, err)
	}
	if err := os.Rename(tmpName, s.path(handle.OperationID)); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("control: publish operation handle %s: %w", handle.OperationID, err)
	}
	if err := util.SyncDir(s.dir); err != nil {
		return err
	}
	return nil
}
