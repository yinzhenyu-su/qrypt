package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// LongOperationRequest is the execution request derived from an asynchronous
// filesystem call. The handle stores the same summary so a restarted Core can
// decide whether stored work must be reattached or marked interrupted.
type LongOperationRequest struct {
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	Destination string `json:"destination,omitempty"`
	Recursive   bool   `json:"recursive,omitempty"`
	Overwrite   bool   `json:"overwrite,omitempty"`
	// Sync carries the sync flags. It is only meaningful when Kind=="sync".
	Sync SyncOptions `json:"sync,omitempty"`
}

// SyncOptions holds the sync flags captured by a long operation handle.
type SyncOptions struct {
	Delete   bool   `json:"delete,omitempty"`
	Hash     bool   `json:"hash,omitempty"`
	Resume   bool   `json:"resume,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
	Compare  string `json:"compare,omitempty"`
	Conflict string `json:"conflict,omitempty"`
}

// ErrSyncRequiresVirtualPaths reports a sync request whose two sides are not
// both virtual VFS paths. Core-executed sync is VFS↔VFS only for now.
var ErrSyncRequiresVirtualPaths = errors.New("control: sync requires virtual paths (/MOUNT/...)")

// SyncDryRunner is implemented by services that can execute a dry-run sync
// synchronously and return its plan without creating a handle.
type SyncDryRunner interface {
	SyncDryRun(ctx context.Context, req LongOperationRequest) (json.RawMessage, error)
}

// SyncOperationSupporter reports that the service executes sync operations.
type SyncOperationSupporter interface {
	SupportsSyncOperation() bool
}

// OperationHandleService executes long operations inside the resident Core.
// The control server owns the transport and the durable handle; the service
// owns task submission, progress aggregation, cancellation and recovery.
type OperationHandleService interface {
	// StartOperation persists execution state for handle and starts the
	// underlying work. It must return once the work is durably submitted, not
	// when it finishes.
	StartOperation(ctx context.Context, store *OperationHandleStore, handle *OperationHandle, req LongOperationRequest) error
	// CancelOperation requests cancellation of the work behind handle. Effects
	// already applied are not rolled back.
	CancelOperation(ctx context.Context, store *OperationHandleStore, handle *OperationHandle) error
	// RecoverOperations reconciles handles left non-terminal by a previous
	// process against the persisted task journal.
	RecoverOperations(ctx context.Context, store *OperationHandleStore) error
}

// SetOperationHandleStore attaches the durable handle store.
func (s *CommandServer) SetOperationHandleStore(store *OperationHandleStore) {
	s.handleStore = store
}

// SetOperationHandleService attaches the Core-side handle executor.
func (s *CommandServer) SetOperationHandleService(service OperationHandleService) {
	s.handleService = service
}

// OperationHandleView is the client-facing snapshot of a handle.
type OperationHandleView struct {
	Schema      int                    `json:"schema"`
	OperationID string                 `json:"operation_id"`
	Kind        string                 `json:"kind"`
	State       OperationHandleState   `json:"state"`
	Revision    uint64                 `json:"revision"`
	Progress    OperationProgress      `json:"progress"`
	TaskIDs     []string               `json:"task_ids,omitempty"`
	Result      *OperationHandleResult `json:"result,omitempty"`
	Error       *OperationHandleError  `json:"error,omitempty"`
	CreatedAt   time.Time              `json:"created_at"`
	StartedAt   *time.Time             `json:"started_at,omitempty"`
	UpdatedAt   time.Time              `json:"updated_at"`
	FinishedAt  *time.Time             `json:"finished_at,omitempty"`
	Replayed    bool                   `json:"replayed,omitempty"`
}

func newOperationHandleView(handle *OperationHandle) OperationHandleView {
	if handle == nil {
		return OperationHandleView{}
	}
	return OperationHandleView{
		Schema:      handle.Schema,
		OperationID: handle.OperationID,
		Kind:        handle.Kind,
		State:       handle.State,
		Revision:    handle.Revision,
		Progress:    handle.Progress,
		TaskIDs:     append([]string(nil), handle.TaskIDs...),
		Result:      handle.Result,
		Error:       handle.Error,
		CreatedAt:   handle.CreatedAt,
		StartedAt:   handle.StartedAt,
		UpdatedAt:   handle.UpdatedAt,
		FinishedAt:  handle.FinishedAt,
	}
}

// asyncRequested reports whether the caller asked for a long-operation handle
// instead of a synchronous call.
func asyncRequested(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("async"))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// longOperationFingerprint derives the idempotency fingerprint for an async FS
// call. It covers the operation kind and the normalized request fields.
func longOperationFingerprint(req LongOperationRequest) string {
	if req.Kind == "sync" {
		return OperationFingerprint("fs.sync", req.Path, req.Destination,
			boolFlag(req.Sync.Delete, "delete"), boolFlag(req.Sync.Hash, "hash"),
			boolFlag(req.Sync.Resume, "resume"), boolFlag(req.Sync.DryRun, "dry_run"),
			req.Sync.Compare, req.Sync.Conflict)
	}
	recursive := "recursive=0"
	if req.Recursive {
		recursive = "recursive=1"
	}
	overwrite := "overwrite=0"
	if req.Overwrite {
		overwrite = "overwrite=1"
	}
	return OperationFingerprint("fs."+req.Kind, req.Path, req.Destination, recursive, overwrite)
}

// startLongOperation persists a handle for a new async call and asks the Core
// service to start the work. It returns the handle that the caller should
// respond with and whether the call was an idempotent replay.
func boolFlag(v bool, name string) string {
	if v {
		return name + "=1"
	}
	return name + "=0"
}

func (s *CommandServer) startLongOperation(ctx context.Context, r *http.Request, req LongOperationRequest) (*OperationHandle, bool, error) {
	if s.handleStore == nil {
		return nil, false, fmt.Errorf("control: long operation store unavailable")
	}
	if s.handleService == nil {
		return nil, false, fmt.Errorf("control: long operation service unavailable")
	}
	id := strings.TrimSpace(r.Header.Get(OperationIDHeader))
	if id == "" {
		generated, err := newOperationID()
		if err != nil {
			return nil, false, err
		}
		id = generated
	}
	fingerprint := longOperationFingerprint(req)
	requestJSON, err := json.Marshal(req)
	if err != nil {
		return nil, false, err
	}
	handle, replayed, err := s.handleStore.CreateOrLoad(id, fingerprint, func() (OperationHandle, error) {
		return OperationHandle{
			Kind:    req.Kind,
			Request: requestJSON,
			State:   OperationHandleQueued,
		}, nil
	})
	if err != nil {
		return nil, false, err
	}
	if replayed {
		return handle, true, nil
	}
	if err := s.handleService.StartOperation(ctx, s.handleStore, handle, req); err != nil {
		handle.State = OperationHandleFailed
		handle.Error = &OperationHandleError{Code: "operation_start_failed", Message: err.Error()}
		handle.Result = &OperationHandleResult{Status: "failed", Code: "operation_start_failed", Message: err.Error()}
		if updateErr := s.handleStore.Update(handle); updateErr != nil {
			return nil, false, updateErr
		}
		return nil, false, err
	}
	// StartOperation persists the running state, but reload so the response
	// reflects what was actually written (and a concurrent watcher update).
	current, err := s.handleStore.Load(id)
	if err != nil {
		return nil, false, err
	}
	if current == nil {
		return handle, false, nil
	}
	return current, false, nil
}

// writeLongOperationStarted writes the accepted (202) or replayed (200)
// response for an async call.
func writeLongOperationStarted(w http.ResponseWriter, handle *OperationHandle, replayed bool) {
	w.Header().Set(OperationIDHeader, handle.OperationID)
	// A replay of work that is still running is still an accepted long
	// operation (202); only a replay of a terminal record answers 200.
	status := http.StatusAccepted
	if replayed && handle.State.Terminal() {
		status = http.StatusOK
	}
	view := newOperationHandleView(handle)
	view.Replayed = replayed
	w.WriteHeader(status)
	writeJSON(w, view)
}

// writeLongOperationError maps handle store/service failures onto stable
// control-protocol error codes.
func writeLongOperationError(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, ErrOperationConflict):
		writeErrorEnvelope(w, http.StatusConflict, CodeOperationConflict, err.Error(), false, nil)
	case errors.Is(err, ErrOperationNotFound):
		writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, err.Error(), false, nil)
	case errors.Is(err, ErrSyncRequiresVirtualPaths):
		writeErrorEnvelope(w, http.StatusBadRequest, "sync_requires_virtual_paths", err.Error(), false, nil)
	default:
		writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, err.Error(), true, nil)
	}
}
