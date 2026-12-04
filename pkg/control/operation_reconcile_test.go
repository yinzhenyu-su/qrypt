package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func beginKindTestOperation(t *testing.T, store *OperationStore, id, kind, path string) *OperationRecord {
	t.Helper()
	rec, err := store.Begin(id, "sha256:"+id, OperationRecord{
		Kind:   kind,
		Mount:  "loc",
		Path:   path,
		Intent: json.RawMessage(fmt.Sprintf(`{"kind":%q,"path":%q}`, kind, path)),
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", id, err)
	}
	return rec
}

func unknownTestOperation(t *testing.T, store *OperationStore, id, kind, path string) *OperationRecord {
	t.Helper()
	rec := beginKindTestOperation(t, store, id, kind, path)
	if err := store.MarkStarted(rec); err != nil {
		t.Fatalf("MarkStarted(%s): %v", id, err)
	}
	if err := store.MarkUnknown(rec, "outcome_unknown", "crash"); err != nil {
		t.Fatalf("MarkUnknown(%s): %v", id, err)
	}
	return rec
}

func reconcileRequest(t *testing.T, server *CommandServer, request ReconcileRequest) (ReconcileReport, *httptest.ResponseRecorder) {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/operations/reconcile", strings.NewReader(string(body))))
	return decodeReconcileReport(t, rec), rec
}

func decodeReconcileReport(t *testing.T, rec *httptest.ResponseRecorder) ReconcileReport {
	t.Helper()
	var out ReconcileReport
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode report: %v body=%s", err, rec.Body.String())
		}
	}
	return out
}

func TestReconcileClassifyOutcomes(t *testing.T) {
	stub := &fsStub{statErr: errors.New("mount unavailable"), statErrPath: "/loc/unavailable"}
	server, store := newDurableFSTestServer(t, stub)

	intent := beginKindTestOperation(t, store, "op-intent", "mkdir", "/loc/intent")
	mkdir := unknownTestOperation(t, store, "op-mkdir", "mkdir", "/loc/dir")
	remove := unknownTestOperation(t, store, "op-remove", "remove", "/loc/dir")
	flush := unknownTestOperation(t, store, "op-flush", "flush", "/loc/put")
	unavailable := unknownTestOperation(t, store, "op-unavailable", "mkdir", "/loc/unavailable")
	running := unknownTestOperation(t, store, "op-running", "mkdir", "/loc/running")

	server.opInflightMu.Lock()
	server.opInflight = map[string]struct{}{"op-running": {}}
	server.opInflightMu.Unlock()

	cases := []struct {
		rec     *OperationRecord
		outcome string
	}{
		{intent, ReconcileOutcomeAbsent},
		{mkdir, ReconcileOutcomeApplied},
		{remove, ReconcileOutcomeAbsent},
		{flush, ReconcileOutcomeUnobservable},
		{unavailable, ReconcileOutcomeUnobservable},
		{running, ReconcileOutcomeInFlight},
	}
	for _, tc := range cases {
		entry := server.classifyForReconcile(context.Background(), tc.rec)
		if entry.Outcome != tc.outcome {
			t.Errorf("%s outcome = %q, want %q (message %q)", tc.rec.OperationID, entry.Outcome, tc.outcome, entry.Message)
		}
	}
}

func TestReconcileDryRunAndApply(t *testing.T) {
	stub := &fsStub{}
	server, store := newDurableFSTestServer(t, stub)
	unknownTestOperation(t, store, "op-mkdir", "mkdir", "/loc/dir")
	unknownTestOperation(t, store, "op-remove", "remove", "/loc/dir")
	flush := unknownTestOperation(t, store, "op-flush", "flush", "/loc/put")
	beginKindTestOperation(t, store, "op-intent", "mkdir", "/loc/intent")

	dry, rec := reconcileRequest(t, server, ReconcileRequest{})
	if rec.Code != http.StatusOK || !dry.DryRun {
		t.Fatalf("dry run = %d %+v", rec.Code, dry)
	}
	if dry.Applied != 0 {
		t.Fatalf("dry run applied = %d, want 0", dry.Applied)
	}
	for _, id := range []string{"op-mkdir", "op-remove", "op-flush", "op-intent"} {
		loaded, err := store.Load(id)
		if err != nil || loaded == nil {
			t.Fatalf("Load(%s): %v", id, err)
		}
		if loaded.State == OperationStateCompleted || loaded.State == OperationStateAbsent {
			t.Fatalf("dry run changed %s to %q", id, loaded.State)
		}
	}

	applied, rec := reconcileRequest(t, server, ReconcileRequest{Apply: true})
	if rec.Code != http.StatusOK {
		t.Fatalf("apply status = %d body=%s", rec.Code, rec.Body.String())
	}
	if applied.Applied != 3 || applied.Unresolved != 1 {
		t.Fatalf("apply report = %+v, want applied=3 unresolved=1", applied)
	}
	loadedFlush, err := store.Load("op-flush")
	if err != nil || loadedFlush == nil || loadedFlush.State != OperationStateReconciliationRequired {
		t.Fatalf("flush record = %+v err=%v", loadedFlush, err)
	}
	pending, err := store.Pending()
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending) != 1 || pending[0].OperationID != flush.OperationID {
		t.Fatalf("pending after apply = %+v", pending)
	}

	again, rec := reconcileRequest(t, server, ReconcileRequest{Apply: true})
	if rec.Code != http.StatusOK || again.Applied != 0 || again.Unresolved != 1 {
		t.Fatalf("second apply = %d %+v", rec.Code, again)
	}

	// Reconciliation must only read: it never re-runs the mutation.
	if stub.mkdirCalls != 0 || stub.removed != "" || stub.renamed != [2]string{} || len(stub.modTimes) != 0 {
		t.Fatalf("reconcile performed a mutation: %+v", stub)
	}
}

func TestReconcileForget(t *testing.T) {
	stub := &fsStub{}
	server, store := newDurableFSTestServer(t, stub)
	stuck := unknownTestOperation(t, store, "op-stuck", "flush", "/loc/put")

	report, rec := reconcileRequest(t, server, ReconcileRequest{Apply: true, Forget: []string{stuck.OperationID}, Reason: "operator confirmed the upload"})
	if rec.Code != http.StatusOK || report.Forgotten != 1 {
		t.Fatalf("forget = %d %+v body=%s", rec.Code, report, rec.Body.String())
	}
	loaded, err := store.Load(stuck.OperationID)
	if err != nil || loaded == nil || loaded.State != OperationStateAbandoned {
		t.Fatalf("forgotten record = %+v err=%v", loaded, err)
	}

	// Retrying the abandoned id must not execute the write again.
	if _, err := store.Begin(stuck.OperationID, "sha256:op-stuck", OperationRecord{Kind: "flush"}); !errors.Is(err, ErrOperationUnknown) {
		t.Fatalf("Begin(abandoned) = %v", err)
	}

	done := beginTestOperation(t, store, "op-done", "sha256:d")
	if err := store.Complete(done, OperationResult{Status: "succeeded"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	report, rec = reconcileRequest(t, server, ReconcileRequest{Apply: true, Forget: []string{"op-done"}})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != CodeConflict {
		t.Fatalf("forget completed = %d %s", rec.Code, rec.Body.String())
	}
	report, rec = reconcileRequest(t, server, ReconcileRequest{Apply: true, Forget: []string{"op-missing"}})
	if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != CodeOperationNotFound {
		t.Fatalf("forget missing = %d %s", rec.Code, rec.Body.String())
	}
	report, rec = reconcileRequest(t, server, ReconcileRequest{Forget: []string{stuck.OperationID}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("forget without apply = %d %s", rec.Code, rec.Body.String())
	}
}

func TestReconcileRouteIsNotAnOperationID(t *testing.T) {
	server, store := newDurableFSTestServer(t, &fsStub{})
	unknownTestOperation(t, store, "op-route", "mkdir", "/loc/dir")
	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/operations/reconcile", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reconcile status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/operations/op-route", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET by id status = %d body=%s", rec.Code, rec.Body.String())
	}
	var view OperationView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.OperationID != "op-route" {
		t.Fatalf("view = %+v err=%v", view, err)
	}
}
