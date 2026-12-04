package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Reconciliation outcomes reported for one pending record.
const (
	ReconcileOutcomeApplied      = "applied"
	ReconcileOutcomeAbsent       = "absent"
	ReconcileOutcomeUnobservable = "unobservable"
	ReconcileOutcomeInFlight     = "in-flight"
	ReconcileOutcomeUnresolved   = "unresolved"
)

// ReconcileRequest asks the Core to re-check and, when Apply is set, settle
// pending durable write-operation records. Forget lists operation IDs an
// operator explicitly abandons; it requires Apply.
type ReconcileRequest struct {
	Apply  bool     `json:"apply"`
	Forget []string `json:"forget,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// ReconcileEntry is the stable per-record report of a reconciliation pass.
type ReconcileEntry struct {
	OperationID string `json:"operation_id"`
	Kind        string `json:"kind"`
	Path        string `json:"path,omitempty"`
	State       string `json:"state"`
	Outcome     string `json:"outcome"`
	Message     string `json:"message,omitempty"`
}

// ReconcileReport is the stable response of the reconciliation endpoint and
// `qrypt core ops reconcile --json`.
type ReconcileReport struct {
	DryRun     bool             `json:"dry_run"`
	Entries    []ReconcileEntry `json:"entries"`
	Applied    int              `json:"applied"`
	Forgotten  int              `json:"forgotten"`
	Unresolved int              `json:"unresolved"`
}

// handleOperationsReconcile serves POST /v1/operations/reconcile. It never
// executes a remote write: classification only reads through FSService.
func (s *CommandServer) handleOperationsReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var req ReconcileRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := decoder.Decode(&req); err != nil {
		writeBadRequest(w, "invalid reconciliation request: "+err.Error())
		return
	}
	if !req.Apply && len(req.Forget) > 0 {
		writeBadRequest(w, "forgetting records requires apply=true")
		return
	}
	if s.opStore == nil {
		writeJSON(w, ReconcileReport{DryRun: !req.Apply, Entries: []ReconcileEntry{}})
		return
	}

	// Validate every forget target before mutating anything so a bad request
	// cannot leave a partially applied reconciliation behind.
	forgets := make([]*OperationRecord, 0, len(req.Forget))
	for _, id := range req.Forget {
		rec, err := s.opStore.Load(strings.TrimSpace(id))
		if err != nil {
			writeErrorEnvelope(w, http.StatusBadRequest, CodeInvalid, err.Error(), false, nil)
			return
		}
		if rec == nil {
			writeErrorEnvelope(w, http.StatusNotFound, CodeOperationNotFound, "operation not found", false, map[string]any{"operation_id": id})
			return
		}
		if rec.State != OperationStateReconciliationRequired {
			writeErrorEnvelope(w, http.StatusConflict, CodeConflict,
				fmt.Sprintf("operation %s is %q, only reconciliation_required records can be forgotten", rec.OperationID, rec.State), false, nil)
			return
		}
		forgets = append(forgets, rec)
	}
	for _, rec := range forgets {
		if err := s.opStore.Abandon(rec, "forgotten_by_operator", req.Reason); err != nil {
			writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, err.Error(), false, nil)
			return
		}
	}

	report := ReconcileReport{DryRun: !req.Apply, Entries: make([]ReconcileEntry, 0, len(forgets))}
	for _, rec := range forgets {
		report.Forgotten++
		report.Entries = append(report.Entries, ReconcileEntry{
			OperationID: rec.OperationID,
			Kind:        rec.Kind,
			Path:        rec.Path,
			State:       rec.State,
			Outcome:     "forgotten",
			Message:     req.Reason,
		})
	}

	pending, err := s.opStore.Pending()
	if err != nil {
		writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, "operation store unavailable: "+err.Error(), false, nil)
		return
	}
	for _, rec := range pending {
		if r.Context().Err() != nil {
			break
		}
		entry := s.classifyForReconcile(r.Context(), rec)
		if req.Apply {
			switch entry.Outcome {
			case ReconcileOutcomeApplied:
				if err := s.opStore.Complete(rec, OperationResult{
					Status:     "succeeded",
					Code:       "reconciled_applied",
					HTTPStatus: http.StatusOK,
					Response:   json.RawMessage(`{"ok":true,"reconciled":true}`),
				}); err != nil {
					writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, err.Error(), false, nil)
					return
				}
				entry.State = rec.State
				report.Applied++
			case ReconcileOutcomeAbsent:
				if err := s.opStore.MarkAbsent(rec); err != nil {
					writeErrorEnvelope(w, http.StatusInternalServerError, CodeUnavailable, err.Error(), false, nil)
					return
				}
				entry.State = rec.State
				report.Applied++
			}
		}
		if entry.Outcome == ReconcileOutcomeUnobservable || entry.Outcome == ReconcileOutcomeInFlight || entry.Outcome == ReconcileOutcomeUnresolved {
			report.Unresolved++
		}
		report.Entries = append(report.Entries, entry)
	}
	writeJSON(w, report)
}

// reconcilableKind reports whether the operation kind has a cheap, verifiable
// postcondition that can prove the remote call did not take effect.
func reconcilableKind(kind string) bool {
	switch kind {
	case "mkdir", "create", "remove", "rename", "truncate", "write", "upload", "setmodtime", "copy":
		return true
	}
	return false
}

// classifyForReconcile reports what a pending record would settle to. It is
// read-only and shares postcondition logic with startup recovery.
func (s *CommandServer) classifyForReconcile(ctx context.Context, rec *OperationRecord) ReconcileEntry {
	entry := ReconcileEntry{
		OperationID: rec.OperationID,
		Kind:        rec.Kind,
		Path:        rec.Path,
		State:       rec.State,
	}
	if s.operationInFlight(rec.OperationID) {
		entry.Outcome = ReconcileOutcomeInFlight
		entry.Message = "operation is currently executing"
		return entry
	}
	if rec.State == OperationStateIntent {
		entry.Outcome = ReconcileOutcomeAbsent
		entry.Message = "remote call never started"
		return entry
	}
	// Only operations with a verifiable postcondition may be settled as
	// "absent" (retryable). A published upload (flush) may have reached the
	// remote even when nothing is observable afterwards, so it must stay
	// reconciliation_required instead of being replayed blindly.
	if !reconcilableKind(rec.Kind) {
		entry.Outcome = ReconcileOutcomeUnobservable
		entry.Message = "operation kind has no verifiable postcondition"
		return entry
	}
	applied, checked := s.classifyOperation(ctx, rec)
	switch {
	case !checked:
		entry.Outcome = ReconcileOutcomeUnobservable
		entry.Message = "postcondition cannot be observed"
	case applied:
		entry.Outcome = ReconcileOutcomeApplied
	default:
		entry.Outcome = ReconcileOutcomeAbsent
	}
	return entry
}

// operationInFlight reports whether the running Core is executing id right
// now. Records from a previous process are never in this set.
func (s *CommandServer) operationInFlight(id string) bool {
	s.opInflightMu.Lock()
	defer s.opInflightMu.Unlock()
	_, ok := s.opInflight[id]
	return ok
}
