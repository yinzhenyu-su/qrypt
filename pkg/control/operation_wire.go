package control

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// mutationIntent is the durable, content-free description of one write
// attempt. It is stored on OperationRecord.Intent and reused by recovery to
// decide applied/absent/unknown; it never carries file bytes or credentials.
type mutationIntent struct {
	Kind          string    `json:"kind"`
	Mount         string    `json:"mount,omitempty"`
	Path          string    `json:"path,omitempty"`
	Source        string    `json:"source,omitempty"`
	Destination   string    `json:"destination,omitempty"`
	Dir           bool      `json:"dir,omitempty"`
	Size          *int64    `json:"size,omitempty"`
	Offset        *int64    `json:"offset,omitempty"`
	Length        int64     `json:"length,omitempty"`
	ContentSHA256 string    `json:"content_sha256,omitempty"`
	ModTime       time.Time `json:"mod_time,omitempty"`
	Recursive     bool      `json:"recursive,omitempty"`
	Force         bool      `json:"force,omitempty"`
}

const mutationIntentMaxBytes = 1 << 20

// readMutationIntent parses enough of the mutation request to persist an
// intent before the remote call. It consumes the body and returns the bytes so
// the wrapped handler can replay them.
func readMutationIntent(r *http.Request, op string) (*mutationIntent, []byte, error) {
	if r.Method != http.MethodPost {
		return nil, nil, nil
	}
	intent := &mutationIntent{Kind: op}
	if op == "write" || op == "upload" {
		path, err := fsQueryPath(r)
		if err != nil {
			return nil, nil, err
		}
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		data, err := io.ReadAll(io.LimitReader(r.Body, MaxWriteBytes+1))
		if err != nil {
			return nil, nil, fmt.Errorf("read write body: %w", err)
		}
		if len(data) > MaxWriteBytes {
			return nil, nil, fmt.Errorf("write body exceeds %d bytes", MaxWriteBytes)
		}
		sum := sha256.Sum256(data)
		intent.Path = path
		intent.Mount = mutationMount(path)
		intent.Offset = &offset
		intent.Length = int64(len(data))
		intent.ContentSHA256 = hex.EncodeToString(sum[:])
		return intent, data, nil
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, mutationIntentMaxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read request body: %w", err)
	}
	if len(data) > mutationIntentMaxBytes {
		return nil, nil, fmt.Errorf("request body exceeds %d bytes", mutationIntentMaxBytes)
	}
	switch op {
	case "mkdir":
		var req fsPathRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("invalid request: %w", err)
		}
		intent.Path = req.Path
	case "remove":
		var req fsRemoveRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("invalid request: %w", err)
		}
		intent.Path = req.Path
		intent.Dir = req.Dir
	case "rename":
		var req fsRenameRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("invalid request: %w", err)
		}
		intent.Source = req.Source
		intent.Destination = req.Destination
		intent.Path = req.Source
	case "truncate":
		var req fsTruncateRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("invalid request: %w", err)
		}
		intent.Path = req.Path
		intent.Size = &req.Size
	case "setmodtime":
		var req fsSetModTimeRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("invalid request: %w", err)
		}
		intent.Path = req.Path
		intent.ModTime = req.ModTime
	case "copy":
		var req FSCopyRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, nil, fmt.Errorf("invalid request: %w", err)
		}
		intent.Source = req.Source
		intent.Destination = req.Destination
		intent.Path = req.Source
		intent.Recursive = req.Recursive
		intent.Force = req.Force
	default:
		return nil, nil, fmt.Errorf("unsupported mutation %q", op)
	}
	if intent.Mount == "" {
		intent.Mount = mutationMount(intent.Path)
	}
	return intent, data, nil
}

// mutationMount derives the mount name from the first namespace path segment.
// The command data plane addresses the same namespace FUSE does, so
// "/mount/dir/file" belongs to "mount".
func mutationMount(path string) string {
	trimmed := strings.TrimPrefix(path, "/")
	if i := strings.IndexByte(trimmed, '/'); i >= 0 {
		return trimmed[:i]
	}
	return trimmed
}

// fingerprintParts returns the canonical request identity for idempotency.
// Two retries must derive the same parts; any payload difference changes the
// fingerprint and turns a reused operation id into a conflict.
func (m *mutationIntent) fingerprintParts(op string) []string {
	parts := []string{op, m.Mount, m.Path}
	switch op {
	case "remove":
		parts = append(parts, strconv.FormatBool(m.Dir))
	case "rename", "copy":
		parts = append(parts, m.Source, m.Destination)
		if op == "copy" {
			parts = append(parts, strconv.FormatBool(m.Recursive), strconv.FormatBool(m.Force))
		}
	case "truncate":
		parts = append(parts, int64String(m.Size))
	case "upload":
		parts = append(parts, int64String(m.Offset), strconv.FormatInt(m.Length, 10), m.ContentSHA256)
	case "setmodtime":
		parts = append(parts, m.ModTime.UTC().Format(time.RFC3339Nano))
	}
	return parts
}

func int64String(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}

// handleFSMutation executes a mutation at most once per operation id. With a
// durable store installed it persists intent/result around the remote call so
// a restart can classify the attempt instead of guessing; without one it keeps
// the legacy in-memory replay so standalone command servers behave as before.
func (s *CommandServer) handleFSMutation(w http.ResponseWriter, r *http.Request, op string) {
	if s.opStore == nil {
		s.handleFSMutationLegacy(w, r, op, strings.TrimSpace(r.Header.Get(OperationIDHeader)))
		return
	}
	intent, body, err := readMutationIntent(r, op)
	if err != nil {
		writeBadRequest(w, err.Error())
		return
	}
	if intent == nil {
		// A non-POST request is answered by the wrapped handler; there is no
		// remote effect to record.
		s.handleFSOperation(w, r, op)
		return
	}
	s.handleDurableMutation(w, r, op, intent, body, func(recorder *bufferedResponseWriter) {
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.handleFSOperation(recorder, r, op)
	})
}

// handleDurableMutation records the intent before execute runs and the result
// after it returns. It is shared by the request-shaped mutations and the
// upload chunk so every write entry point uses the same replay/unknown rules.
func (s *CommandServer) handleDurableMutation(w http.ResponseWriter, r *http.Request, op string, intent *mutationIntent, body []byte, execute func(*bufferedResponseWriter)) {
	id := strings.TrimSpace(r.Header.Get(OperationIDHeader))
	if id == "" {
		generated, err := newOperationID()
		if err != nil {
			writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, "cannot allocate an operation id", false, nil)
			return
		}
		id = generated
	}
	w.Header().Set(OperationIDHeader, id)
	if !operationIDPattern.MatchString(id) {
		writeBadRequest(w, fmt.Sprintf("invalid operation id %q", id))
		return
	}
	if !s.claimOperation(id) {
		writeErrorEnvelope(w, http.StatusConflict, CodeOperationInProgress, "operation is already in progress", false, map[string]any{"operation_id": id})
		return
	}
	defer s.releaseOperation(id)

	intentJSON, err := json.Marshal(intent)
	if err != nil {
		writeBadRequest(w, "cannot encode operation intent: "+err.Error())
		return
	}
	record := OperationRecord{Kind: op, Mount: intent.Mount, Path: intent.Path, Intent: intentJSON}
	rec, err := s.opStore.Begin(id, OperationFingerprint(intent.fingerprintParts(op)...), record)
	if err != nil {
		s.writeOperationStoreError(w, err, id)
		return
	}
	operationCrashPoint("intent_written")
	if rec.Replayable() {
		writeReplayedOperation(w, rec)
		return
	}
	if err := s.opStore.MarkStarted(rec); err != nil {
		s.writeOperationStoreError(w, err, id)
		return
	}
	operationCrashPoint("started_written")

	recorder := newBufferedResponseWriter()
	execute(recorder)
	operationCrashPoint("remote_returned")

	switch {
	case recorder.status >= http.StatusOK && recorder.status < http.StatusMultipleChoices:
		result := OperationResult{Status: "succeeded", HTTPStatus: recorder.status}
		if recorder.body.Len() > 0 && json.Valid(recorder.body.Bytes()) {
			result.Response = append(json.RawMessage(nil), recorder.body.Bytes()...)
		}
		if err := s.opStore.Complete(rec, result); err != nil {
			s.writeOperationStoreError(w, err, id)
			return
		}
		operationCrashPoint("result_written")
		recorder.flushTo(w)
	case recorder.status >= http.StatusBadRequest && recorder.status < http.StatusInternalServerError:
		result := OperationResult{Status: "failed", Code: "request_failed", HTTPStatus: recorder.status}
		if recorder.body.Len() > 0 {
			result.Response = append(json.RawMessage(nil), recorder.body.Bytes()...)
		}
		if err := s.opStore.Complete(rec, result); err != nil {
			s.writeOperationStoreError(w, err, id)
			return
		}
		operationCrashPoint("result_written")
		recorder.flushTo(w)
	default:
		// A 5xx may have reached the remote, so the outcome is not provable.
		message := strings.TrimSpace(recorder.body.String())
		if message == "" {
			message = "mutation outcome not confirmed"
		}
		if err := s.opStore.MarkUnknown(rec, "outcome_unknown", message); err != nil {
			s.writeOperationStoreError(w, err, id)
			return
		}
		operationCrashPoint("result_written")
		writeErrorEnvelope(w, http.StatusConflict, CodeOutcomeUnknown,
			"mutation outcome is unknown; retry the same operation id to query it, do not repeat the write blindly",
			false, map[string]any{"operation_id": id})
	}
}

// handleFSMutationLegacy is the pre-store in-process memo path. It is kept for
// command servers that do not own a state directory (tests, embedded clients).
func (s *CommandServer) handleFSMutationLegacy(w http.ResponseWriter, r *http.Request, op, id string) {
	if id == "" || s.operations == nil {
		s.handleFSOperation(w, r, op)
		return
	}
	if entry, ok := s.operations.lookup(id); ok {
		for key, values := range entry.header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(entry.status)
		_, _ = w.Write(entry.payload)
		return
	}
	recorder := newBufferedResponseWriter()
	s.handleFSOperation(recorder, r, op)
	if recorder.status >= http.StatusOK && recorder.status < http.StatusMultipleChoices {
		s.operations.store(id, recorder.status, recorder.header, recorder.body.Bytes())
	}
	recorder.flushTo(w)
}

func writeReplayedOperation(w http.ResponseWriter, rec *OperationRecord) {
	w.Header().Set(OperationIDHeader, rec.OperationID)
	if rec.Result == nil {
		writeErrorEnvelope(w, http.StatusConflict, CodeOutcomeUnknown, "operation result unavailable", false, map[string]any{"operation_id": rec.OperationID})
		return
	}
	status := rec.Result.HTTPStatus
	if status < 100 || status > 599 {
		status = http.StatusOK
	}
	if len(rec.Result.Response) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(rec.Result.Response)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "operation_id": rec.OperationID})
}

func (s *CommandServer) writeOperationStoreError(w http.ResponseWriter, err error, id string) {
	switch {
	case errors.Is(err, ErrOperationConflict):
		writeErrorEnvelope(w, http.StatusConflict, CodeOperationConflict, "operation id reused with a different request", false, map[string]any{"operation_id": id})
	case errors.Is(err, ErrOperationInProgress):
		writeErrorEnvelope(w, http.StatusConflict, CodeOperationInProgress, "operation is already in progress", false, map[string]any{"operation_id": id})
	case errors.Is(err, ErrOperationUnknown):
		writeErrorEnvelope(w, http.StatusConflict, CodeOutcomeUnknown, "operation outcome is unknown and needs reconciliation", false, map[string]any{"operation_id": id})
	case errors.Is(err, ErrOperationNotFound):
		writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation not found", false, map[string]any{"operation_id": id})
	default:
		writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, "operation store unavailable: "+err.Error(), false, map[string]any{"operation_id": id})
	}
}

func newOperationID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func (s *CommandServer) claimOperation(id string) bool {
	s.opInflightMu.Lock()
	defer s.opInflightMu.Unlock()
	if s.opInflight == nil {
		s.opInflight = make(map[string]struct{})
	}
	if _, ok := s.opInflight[id]; ok {
		return false
	}
	s.opInflight[id] = struct{}{}
	return true
}

func (s *CommandServer) releaseOperation(id string) {
	s.opInflightMu.Lock()
	delete(s.opInflight, id)
	s.opInflightMu.Unlock()
}

// OperationView is the read-only wire view of one operation record.
type OperationView struct {
	OperationID    string           `json:"operation_id"`
	Kind           string           `json:"kind"`
	Mount          string           `json:"mount,omitempty"`
	Path           string           `json:"path,omitempty"`
	Fingerprint    string           `json:"fingerprint"`
	State          string           `json:"state"`
	AttemptStarted bool             `json:"attempt_started"`
	CreatedAt      time.Time        `json:"created_at"`
	StartedAt      time.Time        `json:"started_at,omitempty"`
	CompletedAt    time.Time        `json:"completed_at,omitempty"`
	Result         *OperationResult `json:"result,omitempty"`
	Error          *OperationError  `json:"error,omitempty"`
}

func operationView(rec *OperationRecord) OperationView {
	return OperationView{
		OperationID:    rec.OperationID,
		Kind:           rec.Kind,
		Mount:          rec.Mount,
		Path:           rec.Path,
		Fingerprint:    rec.Fingerprint,
		State:          rec.State,
		AttemptStarted: rec.AttemptStarted,
		CreatedAt:      rec.CreatedAt,
		StartedAt:      rec.StartedAt,
		CompletedAt:    rec.CompletedAt,
		Result:         rec.Result,
		Error:          rec.Error,
	}
}

func (s *CommandServer) handleOperationGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if s.opStore == nil {
		writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation records are not enabled", false, nil)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/operations/")
	if id == "" || strings.Contains(id, "/") {
		writeNotFound(w, "operation id required")
		return
	}
	rec, err := s.opStore.Load(id)
	if err != nil {
		writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, "operation store unavailable: "+err.Error(), false, map[string]any{"operation_id": id})
		return
	}
	if rec == nil {
		writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation not found", false, map[string]any{"operation_id": id})
		return
	}
	writeJSON(w, operationView(rec))
}

// OperationsList is the read-only list response for `qrypt core ops list`.
type OperationsList struct {
	Operations []OperationView `json:"operations"`
	Pending    int             `json:"pending"`
}

func (s *CommandServer) handleOperationsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if s.opStore == nil {
		writeJSON(w, OperationsList{Operations: []OperationView{}})
		return
	}
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeBadRequest(w, "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	if limit > 500 {
		limit = 500
	}
	stateFilter := strings.TrimSpace(r.URL.Query().Get("state"))
	records, err := s.opStore.List(func(rec *OperationRecord) bool {
		if stateFilter == "" {
			return true
		}
		if stateFilter == "pending" {
			return rec.NeedsAttention()
		}
		return rec.State == stateFilter
	})
	if err != nil {
		writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, "operation store unavailable: "+err.Error(), false, nil)
		return
	}
	views := make([]OperationView, 0, min(limit, len(records)))
	for _, rec := range records {
		views = append(views, operationView(rec))
		if len(views) == limit {
			break
		}
	}
	all, err := s.opStore.List(nil)
	if err != nil {
		writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, "operation store unavailable: "+err.Error(), false, nil)
		return
	}
	pending := 0
	for _, rec := range all {
		if rec.NeedsAttention() {
			pending++
		}
	}
	writeJSON(w, OperationsList{Operations: views, Pending: pending})
}

// RecoverOperations classifies operations left unfinished by a previous
// process. It runs once at Core startup, bounded by ctx, and never re-executes
// a remote write: applied attempts record their observed result, provably
// absent attempts stay retryable, and everything else becomes visible
// reconciliation_required.
func (s *CommandServer) RecoverOperations(ctx context.Context) error {
	if s.opStore == nil || s.fs == nil {
		return nil
	}
	pending, err := s.opStore.Pending()
	if err != nil {
		return err
	}
	for _, rec := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch rec.State {
		case OperationStateIntent:
			// The intent was persisted but the started marker never was, so
			// the remote call provably did not happen.
			if err := s.opStore.MarkAbsent(rec); err != nil {
				return err
			}
		case OperationStateStarted:
			applied, checked := s.classifyOperation(ctx, rec)
			if !checked {
				continue
			}
			if applied {
				if err := s.opStore.Complete(rec, OperationResult{
					Status:     "succeeded",
					Code:       "recovered_applied",
					HTTPStatus: http.StatusOK,
					Response:   json.RawMessage(`{"ok":true,"recovered":true}`),
				}); err != nil {
					return err
				}
				continue
			}
			if err := s.opStore.MarkUnknown(rec, "outcome_unknown", "postcondition not verified after restart"); err != nil {
				return err
			}
		}
	}
	return nil
}

// classifyOperation checks an operation's postcondition against current
// remote/local state. checked=false means the state could not be observed and
// the record must stay pending.
func (s *CommandServer) classifyOperation(ctx context.Context, rec *OperationRecord) (applied, checked bool) {
	var intent mutationIntent
	if len(rec.Intent) > 0 {
		if err := json.Unmarshal(rec.Intent, &intent); err != nil {
			return false, false
		}
	}
	switch rec.Kind {
	case "mkdir", "create":
		_, err := s.fs.Stat(ctx, intent.Path)
		switch {
		case err == nil:
			return true, true
		case errors.Is(err, drive.ErrNotFound):
			return false, true
		default:
			return false, false
		}
	case "remove":
		_, err := s.fs.Stat(ctx, intent.Path)
		switch {
		case errors.Is(err, drive.ErrNotFound):
			return true, true
		case err == nil:
			return false, true
		default:
			return false, false
		}
	case "rename":
		_, srcErr := s.fs.Stat(ctx, intent.Source)
		_, dstErr := s.fs.Stat(ctx, intent.Destination)
		if errors.Is(srcErr, drive.ErrNotFound) && dstErr == nil {
			return true, true
		}
		if srcErr == nil || dstErr == nil || errors.Is(srcErr, drive.ErrNotFound) || errors.Is(dstErr, drive.ErrNotFound) {
			return false, true
		}
		return false, false
	case "truncate":
		if intent.Size == nil {
			return false, false
		}
		entry, err := s.fs.Stat(ctx, intent.Path)
		if errors.Is(err, drive.ErrNotFound) {
			return false, true
		}
		if err != nil {
			return false, false
		}
		return entry.Size == *intent.Size, true
	case "write", "upload":
		if intent.Offset == nil || intent.ContentSHA256 == "" {
			return false, false
		}
		entry, err := s.fs.Stat(ctx, intent.Path)
		if errors.Is(err, drive.ErrNotFound) {
			return false, true
		}
		if err != nil {
			return false, false
		}
		if entry.Size < *intent.Offset+intent.Length {
			return false, true
		}
		actual, err := hashOperationRange(ctx, s.fs, intent.Path, *intent.Offset, intent.Length)
		if err != nil {
			return false, false
		}
		return actual == intent.ContentSHA256, true
	case "setmodtime":
		entry, err := s.fs.Stat(ctx, intent.Path)
		if errors.Is(err, drive.ErrNotFound) {
			return false, true
		}
		if err != nil {
			return false, false
		}
		return entry.ModTime.Equal(intent.ModTime), true
	case "copy":
		_, err := s.fs.Stat(ctx, intent.Destination)
		switch {
		case err == nil:
			return true, true
		case errors.Is(err, drive.ErrNotFound):
			return false, true
		default:
			return false, false
		}
	default:
		// flush publishes pending bytes and there is no cheap provable
		// postcondition, so the attempt stays reconcilable instead of being
		// guessed or retried blindly.
		return false, true
	}
}

func hashOperationRange(ctx context.Context, fs FSService, path string, offset, length int64) (string, error) {
	stream, err := fs.ReadStream(ctx, path, offset, length, false)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, io.LimitReader(stream, length)); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
