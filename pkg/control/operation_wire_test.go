package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

func newDurableFSTestServer(t *testing.T, stub FSService) (*CommandServer, *OperationStore) {
	t.Helper()
	store, err := newOperationStore(t.TempDir(), func() time.Time {
		return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("newOperationStore: %v", err)
	}
	return &CommandServer{fs: stub, opStore: store, operations: newOperationMemo()}, store
}

func mutationRequest(path, body, operationID string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if operationID != "" {
		req.Header.Set(OperationIDHeader, operationID)
	}
	return req
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var left, right any
	if err := json.Unmarshal(a, &left); err != nil {
		t.Fatalf("decode left: %v body=%s", err, a)
	}
	if err := json.Unmarshal(b, &right); err != nil {
		t.Fatalf("decode right: %v body=%s", err, b)
	}
	return reflect.DeepEqual(left, right)
}

func decodeErrorCode(t *testing.T, recorder *httptest.ResponseRecorder) ErrorCode {
	t.Helper()
	var envelope ErrorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, recorder.Body.String())
	}
	return envelope.Error.Code
}

func TestDurableMutationReplaysAndConflicts(t *testing.T) {
	stub := &fsStub{}
	server, store := newDurableFSTestServer(t, stub)

	first := httptest.NewRecorder()
	server.handleFS(first, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/dir"}`, "op-mkdir"))
	if first.Code != http.StatusOK {
		t.Fatalf("first mkdir status = %d body=%s", first.Code, first.Body.String())
	}
	if stub.mkdirCalls != 1 {
		t.Fatalf("mkdir calls = %d, want 1", stub.mkdirCalls)
	}
	if got := first.Header().Get(OperationIDHeader); got != "op-mkdir" {
		t.Fatalf("operation id header = %q", got)
	}

	replay := httptest.NewRecorder()
	server.handleFS(replay, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/dir"}`, "op-mkdir"))
	if replay.Code != first.Code || !sameJSON(t, replay.Body.Bytes(), first.Body.Bytes()) {
		t.Fatalf("replay = %d/%s, want %d/%s", replay.Code, replay.Body.String(), first.Code, first.Body.String())
	}
	if stub.mkdirCalls != 1 {
		t.Fatalf("mkdir re-executed on replay: calls = %d", stub.mkdirCalls)
	}
	rec, err := store.Load("op-mkdir")
	if err != nil || rec == nil {
		t.Fatalf("Load: rec=%v err=%v", rec, err)
	}
	if rec.State != OperationStateCompleted || !rec.Replayable() {
		t.Fatalf("record = %+v, want completed replayable", rec)
	}

	conflict := httptest.NewRecorder()
	server.handleFS(conflict, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/other"}`, "op-mkdir"))
	if conflict.Code != http.StatusConflict || decodeErrorCode(t, conflict) != CodeOperationConflict {
		t.Fatalf("conflict = %d %s", conflict.Code, conflict.Body.String())
	}
	if stub.mkdirCalls != 1 {
		t.Fatalf("conflict re-executed the write: calls = %d", stub.mkdirCalls)
	}
}

func TestDurableMutationGeneratesOperationID(t *testing.T) {
	stub := &fsStub{}
	server, store := newDurableFSTestServer(t, stub)

	recorder := httptest.NewRecorder()
	server.handleFS(recorder, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/generated"}`, ""))
	if recorder.Code != http.StatusOK {
		t.Fatalf("mkdir status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	id := recorder.Header().Get(OperationIDHeader)
	if id == "" || !operationIDPattern.MatchString(id) {
		t.Fatalf("generated operation id = %q", id)
	}
	rec, err := store.Load(id)
	if err != nil || rec == nil {
		t.Fatalf("generated record: rec=%v err=%v", rec, err)
	}

	// A second request without an id is a distinct operation and executes.
	second := httptest.NewRecorder()
	server.handleFS(second, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/generated"}`, ""))
	if second.Code != http.StatusOK || stub.mkdirCalls != 2 {
		t.Fatalf("second generated call = %d, calls=%d", second.Code, stub.mkdirCalls)
	}
	if second.Header().Get(OperationIDHeader) == id {
		t.Fatal("two independent requests reused one generated operation id")
	}
}

type failingMkdirStub struct {
	*fsStub
	err error
}

func (s failingMkdirStub) Mkdir(ctx context.Context, path string) (FSEntry, error) {
	return FSEntry{}, s.err
}

func TestDurableMutationUnknownAndDefiniteFailure(t *testing.T) {
	stub := failingMkdirStub{fsStub: &fsStub{}, err: fmt.Errorf("upload part: %w", context.DeadlineExceeded)}
	server, store := newDurableFSTestServer(t, stub)

	unknown := httptest.NewRecorder()
	server.handleFS(unknown, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/slow"}`, "op-slow"))
	if unknown.Code != http.StatusConflict || decodeErrorCode(t, unknown) != CodeOutcomeUnknown {
		t.Fatalf("unknown response = %d %s", unknown.Code, unknown.Body.String())
	}
	rec, err := store.Load("op-slow")
	if err != nil || rec == nil {
		t.Fatalf("Load unknown: rec=%v err=%v", rec, err)
	}
	if rec.State != OperationStateReconciliationRequired {
		t.Fatalf("state = %q, want reconciliation_required", rec.State)
	}
	retry := httptest.NewRecorder()
	server.handleFS(retry, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/slow"}`, "op-slow"))
	if retry.Code != http.StatusConflict || decodeErrorCode(t, retry) != CodeOutcomeUnknown {
		t.Fatalf("retry unknown = %d %s", retry.Code, retry.Body.String())
	}

	definite := failingMkdirStub{fsStub: &fsStub{}, err: fmt.Errorf("%w: /loc/gone", drive.ErrNotFound)}
	server2, _ := newDurableFSTestServer(t, definite)
	notFound := httptest.NewRecorder()
	server2.handleFS(notFound, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/gone"}`, "op-gone"))
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("definite failure status = %d body=%s", notFound.Code, notFound.Body.String())
	}
	replay := httptest.NewRecorder()
	server2.handleFS(replay, mutationRequest("/v1/fs/mkdir", `{"path":"/loc/gone"}`, "op-gone"))
	if replay.Code != http.StatusNotFound || !sameJSON(t, replay.Body.Bytes(), notFound.Body.Bytes()) {
		t.Fatalf("definite replay = %d %s", replay.Code, replay.Body.String())
	}
}

type recoveryStub struct {
	fsStub
	entries map[string]FSEntry
	errs    map[string]error
}

func (s *recoveryStub) Stat(ctx context.Context, path string) (FSEntry, error) {
	if err := s.errs[path]; err != nil {
		return FSEntry{}, err
	}
	if entry, ok := s.entries[path]; ok {
		return entry, nil
	}
	return FSEntry{}, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
}

func TestRecoverOperationsClassifiesPendingRecords(t *testing.T) {
	store, err := newOperationStore(t.TempDir(), func() time.Time {
		return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("newOperationStore: %v", err)
	}

	begin := func(id, kind string, intent string) *OperationRecord {
		rec, err := store.Begin(id, OperationFingerprint(kind, intent), OperationRecord{Kind: kind, Path: "/loc/item", Intent: json.RawMessage(intent)})
		if err != nil {
			t.Fatalf("Begin(%s): %v", id, err)
		}
		return rec
	}

	begin("op-intent", "mkdir", `{"kind":"mkdir","path":"/loc/never"}`)

	startedApplied := begin("op-applied", "mkdir", `{"kind":"mkdir","path":"/loc/made"}`)
	if err := store.MarkStarted(startedApplied); err != nil {
		t.Fatalf("MarkStarted applied: %v", err)
	}

	size := int64(2)
	startedMismatch := begin("op-mismatch", "truncate", fmt.Sprintf(`{"kind":"truncate","path":"/loc/file","size":%d}`, size))
	if err := store.MarkStarted(startedMismatch); err != nil {
		t.Fatalf("MarkStarted mismatch: %v", err)
	}

	startedUnobservable := begin("op-unobservable", "remove", `{"kind":"remove","path":"/loc/locked"}`)
	if err := store.MarkStarted(startedUnobservable); err != nil {
		t.Fatalf("MarkStarted unobservable: %v", err)
	}

	fs := &recoveryStub{
		entries: map[string]FSEntry{"/loc/made": {Path: "/loc/made", IsDir: true}},
		errs:    map[string]error{"/loc/locked": errors.New("backend unavailable")},
	}
	server := &CommandServer{fs: fs, opStore: store}
	if err := server.RecoverOperations(context.Background()); err != nil {
		t.Fatalf("RecoverOperations: %v", err)
	}

	states := map[string]string{}
	for _, id := range []string{"op-intent", "op-applied", "op-mismatch", "op-unobservable"} {
		rec, err := store.Load(id)
		if err != nil || rec == nil {
			t.Fatalf("Load(%s): %v %v", id, rec, err)
		}
		states[id] = rec.State
	}
	want := map[string]string{
		"op-intent":       OperationStateAbsent,
		"op-applied":      OperationStateCompleted,
		"op-mismatch":     OperationStateReconciliationRequired,
		"op-unobservable": OperationStateStarted,
	}
	for id, wantState := range want {
		if states[id] != wantState {
			t.Errorf("%s state = %q, want %q", id, states[id], wantState)
		}
	}
}

func TestOperationQueryAndListHandlers(t *testing.T) {
	stub := &fsStub{}
	server, _ := newDurableFSTestServer(t, stub)
	server.handleFS(httptest.NewRecorder(), mutationRequest("/v1/fs/mkdir", `{"path":"/loc/q"}`, "op-query"))

	get := httptest.NewRecorder()
	server.handleOperationGet(get, httptest.NewRequest(http.MethodGet, "/v1/operations/op-query", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("get status = %d body=%s", get.Code, get.Body.String())
	}
	var view OperationView
	if err := json.Unmarshal(get.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode view: %v", err)
	}
	if view.OperationID != "op-query" || view.State != OperationStateCompleted || view.Kind != "mkdir" {
		t.Fatalf("view = %+v", view)
	}

	missing := httptest.NewRecorder()
	server.handleOperationGet(missing, httptest.NewRequest(http.MethodGet, "/v1/operations/op-missing", nil))
	if missing.Code != http.StatusNotFound || decodeErrorCode(t, missing) != CodeOperationNotFound {
		t.Fatalf("missing = %d %s", missing.Code, missing.Body.String())
	}

	list := httptest.NewRecorder()
	server.handleOperationsList(list, httptest.NewRequest(http.MethodGet, "/v1/operations?state=completed", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", list.Code, list.Body.String())
	}
	var response OperationsList
	if err := json.Unmarshal(list.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(response.Operations) != 1 || response.Operations[0].OperationID != "op-query" {
		t.Fatalf("list = %+v", response)
	}
}

func TestOperationsListPendingView(t *testing.T) {
	stub := &fsStub{}
	server, store := newDurableFSTestServer(t, stub)
	server.handleFS(httptest.NewRecorder(), mutationRequest("/v1/fs/mkdir", `{"path":"/loc/done"}`, "op-done"))

	pending := beginTestOperation(t, store, "op-stuck", "sha256:stuck")
	if err := store.MarkStarted(pending); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	if err := store.MarkUnknown(pending, "outcome_unknown", "timeout"); err != nil {
		t.Fatalf("MarkUnknown: %v", err)
	}

	list := httptest.NewRecorder()
	server.handleOperationsList(list, httptest.NewRequest(http.MethodGet, "/v1/operations?state=pending", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", list.Code, list.Body.String())
	}
	var response OperationsList
	if err := json.Unmarshal(list.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(response.Operations) != 1 || response.Operations[0].OperationID != "op-stuck" {
		t.Fatalf("pending list = %+v, want only op-stuck", response.Operations)
	}
	if response.Pending != 1 {
		t.Fatalf("pending count = %d, want 1", response.Pending)
	}

	all := httptest.NewRecorder()
	server.handleOperationsList(all, httptest.NewRequest(http.MethodGet, "/v1/operations", nil))
	response = OperationsList{}
	if err := json.Unmarshal(all.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode all: %v", err)
	}
	if response.Pending != 1 {
		t.Fatalf("unfiltered pending count = %d, want 1", response.Pending)
	}
}
