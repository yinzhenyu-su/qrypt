package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeOperationHandleService struct {
	mu         sync.Mutex
	started    []LongOperationRequest
	startErr   error
	cancelErr  error
	cancels    []string
	complete   bool
	syncDry    json.RawMessage
	syncDryErr error
}

func (f *fakeOperationHandleService) StartOperation(ctx context.Context, store *OperationHandleStore, handle *OperationHandle, req LongOperationRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	f.started = append(f.started, req)
	now := time.Now().UTC()
	handle.State = OperationHandleRunning
	handle.StartedAt = &now
	handle.TaskIDs = []string{"task-" + handle.OperationID}
	handle.Progress = OperationProgress{ItemsTotal: 1, ItemsDone: 0, Phase: "delete"}
	if f.complete {
		handle.State = OperationHandleSucceeded
		handle.Progress = OperationProgress{ItemsTotal: 1, ItemsDone: 1}
		handle.Result = &OperationHandleResult{Status: "succeeded", Succeeded: 1}
		handle.FinishedAt = &now
	}
	return store.Update(handle)
}

func (f *fakeOperationHandleService) CancelOperation(ctx context.Context, store *OperationHandleStore, handle *OperationHandle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelErr != nil {
		return f.cancelErr
	}
	f.cancels = append(f.cancels, handle.OperationID)
	now := time.Now().UTC()
	handle.State = OperationHandleCanceled
	handle.Result = &OperationHandleResult{Status: "canceled", Canceled: 1}
	handle.FinishedAt = &now
	return store.Update(handle)
}

func (f *fakeOperationHandleService) RecoverOperations(ctx context.Context, store *OperationHandleStore) error {
	return nil
}

func (f *fakeOperationHandleService) SupportsSyncOperation() bool { return true }

func (f *fakeOperationHandleService) SyncDryRun(ctx context.Context, req LongOperationRequest) (json.RawMessage, error) {
	if f.syncDryErr != nil {
		return nil, f.syncDryErr
	}
	return f.syncDry, nil
}

func (f *fakeOperationHandleService) startedRequests() []LongOperationRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]LongOperationRequest(nil), f.started...)
}

func newHandleServerForTest(t *testing.T, stub FSService, service *fakeOperationHandleService) (*CommandServer, *OperationHandleStore) {
	t.Helper()
	store, err := newOperationHandleStore(t.TempDir(), time.Now)
	if err != nil {
		t.Fatalf("newOperationHandleStore: %v", err)
	}
	server := &CommandServer{fs: stub, operations: newOperationMemo()}
	server.SetOperationHandleStore(store)
	server.SetOperationHandleService(service)
	return server, store
}

func serveServer(server *CommandServer, req *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	server.routes().ServeHTTP(recorder, req)
	return recorder
}

func asyncRemoveRequest(operationID string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/fs/remove?async=true", strings.NewReader(`{"path":"/local/dir","dir":true}`))
	if operationID != "" {
		req.Header.Set(OperationIDHeader, operationID)
	}
	return req
}

func decodeHandleView(t *testing.T, recorder *httptest.ResponseRecorder) OperationHandleView {
	t.Helper()
	var view OperationHandleView
	if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode handle view: %v body=%s", err, recorder.Body.String())
	}
	return view
}

func TestAsyncRemoveCreatesHandle(t *testing.T) {
	stub := &fsStub{}
	service := &fakeOperationHandleService{}
	server, store := newHandleServerForTest(t, stub, service)

	recorder := serveServer(server, asyncRemoveRequest("op-async-remove"))
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get(OperationIDHeader); got != "op-async-remove" {
		t.Fatalf("operation id header = %q", got)
	}
	view := decodeHandleView(t, recorder)
	if view.OperationID != "op-async-remove" || view.State != OperationHandleRunning || view.Kind != "remove" {
		t.Fatalf("unexpected view: %+v", view)
	}
	if stub.removed != "" {
		t.Fatalf("async remove executed synchronously on %q", stub.removed)
	}
	handle, err := store.Load("op-async-remove")
	if err != nil || handle == nil {
		t.Fatalf("handle not persisted: %v %v", handle, err)
	}
	if len(handle.TaskIDs) != 1 || handle.Fingerprint == "" {
		t.Fatalf("handle missing task/fingerprint: %+v", handle)
	}
	started := service.startedRequests()
	if len(started) != 1 || started[0].Kind != "remove" || !started[0].Recursive {
		t.Fatalf("service started = %+v", started)
	}
}

func TestAsyncRequiresRecursive(t *testing.T) {
	server, _ := newHandleServerForTest(t, &fsStub{}, &fakeOperationHandleService{})

	recorder := serveServer(server, mutationRequest("/v1/fs/remove?async=true", `{"path":"/local/file"}`, ""))
	if recorder.Code != http.StatusBadRequest || decodeErrorCode(t, recorder) != CodeAsyncRequiresRecursive {
		t.Fatalf("async remove status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	recorder = serveServer(server, mutationRequest("/v1/fs/copy?async=true", `{"source":"/local/a","destination":"/local/b"}`, ""))
	if recorder.Code != http.StatusBadRequest || decodeErrorCode(t, recorder) != CodeAsyncRequiresRecursive {
		t.Fatalf("async copy status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestAsyncReplaySameID(t *testing.T) {
	service := &fakeOperationHandleService{}
	server, _ := newHandleServerForTest(t, &fsStub{}, service)

	first := serveServer(server, asyncRemoveRequest("op-replay"))
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d body=%s", first.Code, first.Body.String())
	}
	second := serveServer(server, asyncRemoveRequest("op-replay"))
	t.Logf("first=%d second=%d started=%d", first.Code, second.Code, len(service.startedRequests()))
	if second.Code != http.StatusAccepted {
		t.Fatalf("replay status = %d body=%s", second.Code, second.Body.String())
	}
	view := decodeHandleView(t, second)
	if !view.Replayed || view.OperationID != "op-replay" {
		t.Fatalf("unexpected replay view: %+v body=%s", view, second.Body.String())
	}
	if got := len(service.startedRequests()); got != 1 {
		t.Fatalf("service started %d times, want 1", got)
	}
}

func TestAsyncStartFailureMarksFailed(t *testing.T) {
	service := &fakeOperationHandleService{startErr: errors.New("task store down")}
	server, store := newHandleServerForTest(t, &fsStub{}, service)

	recorder := serveServer(server, asyncRemoveRequest("op-start-fail"))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	handle, err := store.Load("op-start-fail")
	if err != nil || handle == nil {
		t.Fatalf("handle not persisted: %v %v", handle, err)
	}
	if handle.State != OperationHandleFailed || handle.Error == nil || handle.Error.Code != "operation_start_failed" {
		t.Fatalf("handle = %+v", handle)
	}
}

func TestAsyncCopyCreatesHandle(t *testing.T) {
	service := &fakeOperationHandleService{}
	server, store := newHandleServerForTest(t, &fsStub{}, service)

	req := mutationRequest("/v1/fs/copy?async=true", `{"source":"/local/src","destination":"/local/dst","recursive":true,"force":true}`, "op-async-copy")
	recorder := serveServer(server, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	handle, err := store.Load("op-async-copy")
	if err != nil || handle == nil {
		t.Fatalf("handle not persisted: %v %v", handle, err)
	}
	if handle.Kind != "copy" {
		t.Fatalf("kind = %q", handle.Kind)
	}
	started := service.startedRequests()
	if len(started) != 1 || started[0].Path != "/local/src" || started[0].Destination != "/local/dst" || !started[0].Overwrite {
		t.Fatalf("service started = %+v", started)
	}
}

func TestLongOperationEndpoints(t *testing.T) {
	service := &fakeOperationHandleService{}
	server, _ := newHandleServerForTest(t, &fsStub{}, service)

	if recorder := serveServer(server, asyncRemoveRequest("op-http")); recorder.Code != http.StatusAccepted {
		t.Fatalf("create status = %d body=%s", recorder.Code, recorder.Body.String())
	}

	recorder := serveServer(server, httptest.NewRequest(http.MethodGet, "/v1/control/operations/op-http", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("get status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if view := decodeHandleView(t, recorder); view.State != OperationHandleRunning {
		t.Fatalf("get view = %+v", view)
	}

	recorder = serveServer(server, httptest.NewRequest(http.MethodGet, "/v1/control/operations?state=pending", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var list OperationHandleList
	if err := json.Unmarshal(recorder.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Pending != 1 || len(list.Operations) != 1 || list.Operations[0].OperationID != "op-http" {
		t.Fatalf("list = %+v", list)
	}

	recorder = serveServer(server, httptest.NewRequest(http.MethodGet, "/v1/control/operations/op-http/wait?timeout=50ms", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("wait status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var wait OperationHandleWaitResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &wait); err != nil {
		t.Fatal(err)
	}
	if !wait.TimedOut || wait.State != OperationHandleRunning {
		t.Fatalf("wait = %+v", wait)
	}

	recorder = serveServer(server, httptest.NewRequest(http.MethodPost, "/v1/control/operations/op-http/cancel", nil))
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("cancel status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if view := decodeHandleView(t, recorder); view.State != OperationHandleCanceled {
		t.Fatalf("cancel view = %+v", view)
	}

	recorder = serveServer(server, httptest.NewRequest(http.MethodGet, "/v1/control/operations/op-missing", nil))
	if recorder.Code != http.StatusNotFound || decodeErrorCode(t, recorder) != CodeOperationNotFound {
		t.Fatalf("missing status = %d body=%s", recorder.Code, recorder.Body.String())
	}

	recorder = serveServer(server, httptest.NewRequest(http.MethodPost, "/v1/control/operations/op-http", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("bad method status = %d", recorder.Code)
	}
}

func TestLongOperationWaitReturnsTerminalImmediately(t *testing.T) {
	server, _ := newHandleServerForTest(t, &fsStub{}, &fakeOperationHandleService{complete: true})

	if recorder := serveServer(server, asyncRemoveRequest("op-done")); recorder.Code != http.StatusAccepted {
		t.Fatalf("create status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	recorder := serveServer(server, httptest.NewRequest(http.MethodGet, "/v1/control/operations/op-done/wait", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("wait status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var wait OperationHandleWaitResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &wait); err != nil {
		t.Fatal(err)
	}
	if wait.TimedOut || wait.State != OperationHandleSucceeded || wait.Result == nil {
		t.Fatalf("wait = %+v", wait)
	}
}

func TestLongOperationEventsStream(t *testing.T) {
	server, store := newHandleServerForTest(t, &fsStub{}, &fakeOperationHandleService{})
	handle, _, err := store.CreateOrLoad("op-events", "fp-events", func() (OperationHandle, error) {
		return OperationHandle{Kind: "remove", State: OperationHandleRunning}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.routes())
	defer httpServer.Close()

	resp, err := http.Get(httpServer.URL + "/v1/control/events?operation=op-events&after=0")
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}

	// Complete the handle after the stream is open so the test observes the
	// running snapshot first and the terminal snapshot afterwards.
	go func() {
		time.Sleep(150 * time.Millisecond)
		current, _ := store.Load(handle.OperationID)
		if current == nil {
			return
		}
		current.State = OperationHandleSucceeded
		current.Progress = OperationProgress{ItemsTotal: 1, ItemsDone: 1}
		current.Result = &OperationHandleResult{Status: "succeeded", Succeeded: 1}
		_ = store.Update(current)
	}()

	scanner := bufio.NewScanner(resp.Body)
	var dataLines []string
	deadline := time.Now().Add(3 * time.Second)
	for scanner.Scan() && time.Now().Before(deadline) {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			dataLines = append(dataLines, strings.TrimPrefix(line, "data: "))
			if strings.Contains(line, `"state":"succeeded"`) {
				break
			}
		}
	}
	if len(dataLines) == 0 {
		t.Fatal("no operation events received")
	}
	if !strings.Contains(dataLines[0], `"state":"running"`) {
		t.Fatalf("first event = %s, want running", dataLines[0])
	}
	last := dataLines[len(dataLines)-1]
	if !strings.Contains(last, `"state":"succeeded"`) || !strings.Contains(last, `"status":"succeeded"`) {
		t.Fatalf("terminal event = %s", last)
	}

	// A reconnecting client can resume after the terminal revision and still
	// receive the terminal snapshot while the handle is retained.
	terminal, _ := store.Load("op-events")
	resp, err = http.Get(httpServer.URL + "/v1/control/events?operation=op-events&after=" + strconv.FormatUint(terminal.Revision-1, 10))
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"state":"succeeded"`) {
		t.Fatalf("reconnect body = %s", body)
	}

	missing, err := http.Get(httpServer.URL + "/v1/control/events?operation=op-missing")
	if err != nil {
		t.Fatal(err)
	}
	defer missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing stream status = %d, want 404", missing.StatusCode)
	}
}

func TestSyncOperationRequiresVirtualPaths(t *testing.T) {
	service := &fakeOperationHandleService{startErr: ErrSyncRequiresVirtualPaths}
	server, _ := newHandleServerForTest(t, &fsStub{}, service)
	body := `{"source":"local-dir","destination":"/loc/dst"}`
	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/control/sync", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErrorCode(t, rec); code != "sync_requires_virtual_paths" {
		t.Fatalf("code = %q", code)
	}
	requests := service.startedRequests()
	if len(requests) != 0 {
		t.Fatalf("sync request reached the service: %+v", requests)
	}
}

func TestSyncDryRunReturnsPlanWithoutHandle(t *testing.T) {
	service := &fakeOperationHandleService{syncDry: json.RawMessage(`{"ok":true,"dry_run":true}`)}
	server, store := newHandleServerForTest(t, &fsStub{}, service)
	body := `{"source":"/loc/src","destination":"/loc/dst","dry_run":true}`
	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/control/sync", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != `{"ok":true,"dry_run":true}` {
		t.Fatalf("body = %s", rec.Body.String())
	}
	pending, err := store.Pending()
	if err != nil || len(pending) != 0 {
		t.Fatalf("dry-run created handles: %+v err=%v", pending, err)
	}
}

func TestSyncAsyncCreatesSyncHandle(t *testing.T) {
	service := &fakeOperationHandleService{}
	server, _ := newHandleServerForTest(t, &fsStub{}, service)
	body := `{"source":"/loc/src","destination":"/loc/dst","delete":true,"hash":true}`
	rec := httptest.NewRecorder()
	server.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/control/sync", strings.NewReader(body)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	view := decodeHandleView(t, rec)
	if view.Kind != "sync" || view.State != OperationHandleRunning {
		t.Fatalf("view = %+v", view)
	}
	requests := service.startedRequests()
	if len(requests) != 1 || requests[0].Kind != "sync" || !requests[0].Sync.Delete || !requests[0].Sync.Hash {
		t.Fatalf("requests = %+v", requests)
	}
}
