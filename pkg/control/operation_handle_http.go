package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	operationHandleWaitDefault = 30 * time.Second
	operationHandleWaitMax     = 5 * time.Minute
	operationHandleListDefault = 50
	operationHandleListMax     = 500
	operationHandlePoll        = 100 * time.Millisecond
)

// OperationHandleList is the response of the collection endpoint.
type OperationHandleList struct {
	Operations []OperationHandleView `json:"operations"`
	Pending    int                   `json:"pending"`
}

// OperationHandleWaitResult adds the bounded-wait flag to a handle snapshot.
type OperationHandleWaitResult struct {
	OperationHandleView
	TimedOut bool `json:"timed_out,omitempty"`
}

const longOperationBodyLimit = 1 << 20

// SyncOperationRequest is the published body of POST /v1/control/sync. Both
// sides must be virtual paths (/MOUNT/...); Core-executed sync is VFS↔VFS.
type SyncOperationRequest struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Delete      bool   `json:"delete,omitempty"`
	Hash        bool   `json:"hash,omitempty"`
	Resume      bool   `json:"resume,omitempty"`
	DryRun      bool   `json:"dry_run,omitempty"`
	Compare     string `json:"compare,omitempty"`
	Conflict    string `json:"conflict,omitempty"`
}

func (s *CommandServer) handleSyncOperation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if s.handleStore == nil || s.handleService == nil {
		writeUnavailable(w, "long operation service unavailable")
		return
	}
	var req SyncOperationRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, longOperationBodyLimit))
	if err := decoder.Decode(&req); err != nil {
		writeErrorEnvelope(w, http.StatusBadRequest, CodeInvalid, "invalid sync request: "+err.Error(), false, nil)
		return
	}
	req.Source = strings.TrimSpace(req.Source)
	req.Destination = strings.TrimSpace(req.Destination)
	if req.Source == "" || req.Destination == "" {
		writeErrorEnvelope(w, http.StatusBadRequest, CodeInvalid, "source and destination are required", false, nil)
		return
	}
	opReq := LongOperationRequest{
		Kind:        "sync",
		Path:        req.Source,
		Destination: req.Destination,
		Sync: SyncOptions{
			Delete:   req.Delete,
			Hash:     req.Hash,
			Resume:   req.Resume,
			DryRun:   req.DryRun,
			Compare:  req.Compare,
			Conflict: req.Conflict,
		},
	}
	if req.DryRun {
		runner, ok := s.handleService.(SyncDryRunner)
		if !ok {
			writeErrorEnvelope(w, http.StatusBadRequest, CodeInvalid, "sync dry-run is not supported by this Core", false, nil)
			return
		}
		out, err := runner.SyncDryRun(r.Context(), opReq)
		if err != nil {
			writeLongOperationError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	handle, replayed, err := s.startLongOperation(r.Context(), r, opReq)
	if err != nil {
		writeLongOperationError(w, err)
		return
	}
	writeLongOperationStarted(w, handle, replayed)
}

func (s *CommandServer) handleLongOperationHandles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if s.handleStore == nil {
		writeUnavailable(w, "long operation store unavailable")
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	limit := operationHandleListDefault
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeBadRequest(w, "invalid limit")
			return
		}
		limit = parsed
	}
	if limit > operationHandleListMax {
		limit = operationHandleListMax
	}
	var filter func(*OperationHandle) bool
	switch state {
	case "":
	case "pending":
		filter = func(h *OperationHandle) bool { return h.State.Pending() }
	default:
		want := OperationHandleState(state)
		if !want.Valid() {
			writeBadRequest(w, "invalid state "+state)
			return
		}
		filter = func(h *OperationHandle) bool { return h.State == want }
	}
	handles, err := s.handleStore.List(filter)
	if err != nil {
		writeLongOperationError(w, err)
		return
	}
	if len(handles) > limit {
		handles = handles[:limit]
	}
	pending, err := s.handleStore.Pending()
	if err != nil {
		writeLongOperationError(w, err)
		return
	}
	out := OperationHandleList{Operations: make([]OperationHandleView, 0, len(handles)), Pending: len(pending)}
	for _, handle := range handles {
		out.Operations = append(out.Operations, newOperationHandleView(handle))
	}
	writeJSON(w, out)
}

func (s *CommandServer) handleLongOperationItem(w http.ResponseWriter, r *http.Request) {
	if s.handleStore == nil {
		writeUnavailable(w, "long operation store unavailable")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/control/operations/")
	switch {
	case strings.HasSuffix(rest, "/wait"):
		s.handleLongOperationWait(w, r, strings.TrimSuffix(rest, "/wait"))
	case strings.HasSuffix(rest, "/cancel"):
		s.handleLongOperationCancel(w, r, strings.TrimSuffix(rest, "/cancel"))
	default:
		s.handleLongOperationGet(w, r, rest)
	}
}

func (s *CommandServer) loadOperationHandle(w http.ResponseWriter, id string) (*OperationHandle, bool) {
	id = strings.Trim(strings.TrimSpace(id), "/")
	if id == "" {
		writeBadRequest(w, "missing operation id")
		return nil, false
	}
	handle, err := s.handleStore.Load(id)
	if err != nil {
		writeLongOperationError(w, err)
		return nil, false
	}
	if handle == nil {
		writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation handle not found", false, nil)
		return nil, false
	}
	return handle, true
}

func (s *CommandServer) handleLongOperationGet(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	handle, ok := s.loadOperationHandle(w, id)
	if !ok {
		return
	}
	writeJSON(w, newOperationHandleView(handle))
}

func (s *CommandServer) handleLongOperationWait(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	timeout := operationHandleWaitDefault
	if raw := strings.TrimSpace(r.URL.Query().Get("timeout")); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			writeBadRequest(w, "invalid timeout")
			return
		}
		timeout = parsed
	}
	if timeout > operationHandleWaitMax {
		timeout = operationHandleWaitMax
	}
	handle, ok := s.loadOperationHandle(w, id)
	if !ok {
		return
	}
	resp := OperationHandleWaitResult{OperationHandleView: newOperationHandleView(handle)}
	if handle.State.Terminal() || handle.State == OperationHandleInterrupted {
		writeJSON(w, resp)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	ticker := time.NewTicker(operationHandlePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			current, err := s.handleStore.Load(strings.Trim(strings.TrimSpace(id), "/"))
			if err == nil && current != nil {
				resp.OperationHandleView = newOperationHandleView(current)
			}
			resp.TimedOut = true
			writeJSON(w, resp)
			return
		case <-ticker.C:
			current, err := s.handleStore.Load(strings.Trim(strings.TrimSpace(id), "/"))
			if err != nil {
				writeLongOperationError(w, err)
				return
			}
			if current == nil {
				writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation handle not found", false, nil)
				return
			}
			resp.OperationHandleView = newOperationHandleView(current)
			if current.State.Terminal() || current.State == OperationHandleInterrupted {
				writeJSON(w, resp)
				return
			}
		}
	}
}

func (s *CommandServer) handleLongOperationCancel(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	if s.handleService == nil {
		writeUnavailable(w, "long operation service unavailable")
		return
	}
	handle, ok := s.loadOperationHandle(w, id)
	if !ok {
		return
	}
	if err := s.handleService.CancelOperation(r.Context(), s.handleStore, handle); err != nil {
		if errors.Is(err, ErrOperationNotFound) {
			writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, err.Error(), false, nil)
			return
		}
		writeLongOperationError(w, err)
		return
	}
	current, err := s.handleStore.Load(handle.OperationID)
	if err != nil {
		writeLongOperationError(w, err)
		return
	}
	if current == nil {
		current = handle
	}
	w.Header().Set(OperationIDHeader, current.OperationID)
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, newOperationHandleView(current))
}

// handleLongOperationEvents streams operation snapshots as server-sent events.
// The handle revision is the sequence number, so a reconnecting client can
// resume from after=<last seen revision> and still observe the terminal state
// while the handle is retained.
func (s *CommandServer) handleLongOperationEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	if s.handleStore == nil {
		writeUnavailable(w, "long operation store unavailable")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("operation"))
	if id == "" {
		writeBadRequest(w, "operation is required")
		return
	}
	after := uint64(0)
	if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeBadRequest(w, "invalid after")
			return
		}
		after = parsed
	}
	current, err := s.handleStore.Load(id)
	if err != nil {
		writeLongOperationError(w, err)
		return
	}
	if current == nil {
		writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation handle not found", false, nil)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeUnavailable(w, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for {
		if current.Revision > after {
			payload, err := json.Marshal(newOperationHandleView(current))
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: state\ndata: %s\n\n", current.Revision, payload); err != nil {
				return
			}
			flusher.Flush()
			after = current.Revision
			if current.State.Terminal() || current.State == OperationHandleInterrupted {
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(operationHandlePoll):
		}
		next, err := s.handleStore.Load(id)
		if err != nil || next == nil {
			return
		}
		current = next
	}
}
