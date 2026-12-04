package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

func uploadRequest(path string, offset int64, body, operationID string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/fs/upload?path="+path+"&offset="+strconv.FormatInt(offset, 10), strings.NewReader(body))
	if operationID != "" {
		req.Header.Set(OperationIDHeader, operationID)
	}
	return req
}

func decodeUploadAccepted(t *testing.T, recorder *httptest.ResponseRecorder) int64 {
	t.Helper()
	var result struct {
		Accepted int64 `json:"accepted"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode upload response: %v body=%s", err, recorder.Body.String())
	}
	return result.Accepted
}

func TestFSUploadChunkResumeCommitAndStatus(t *testing.T) {
	stub := &fsStub{}
	server, _ := newDurableFSTestServer(t, stub)

	first := httptest.NewRecorder()
	server.handleFSUpload(first, uploadRequest("/local/a.bin", 0, "hello", "op-up-0"))
	if first.Code != http.StatusOK {
		t.Fatalf("first chunk status = %d body=%s", first.Code, first.Body.String())
	}
	if got := decodeUploadAccepted(t, first); got != 5 {
		t.Fatalf("first accepted = %d, want 5", got)
	}
	if first.Header().Get(OperationIDHeader) != "op-up-0" {
		t.Fatalf("operation id not echoed: %q", first.Header().Get(OperationIDHeader))
	}

	second := httptest.NewRecorder()
	server.handleFSUpload(second, uploadRequest("/local/a.bin", 5, " world", "op-up-1"))
	if second.Code != http.StatusOK {
		t.Fatalf("second chunk status = %d body=%s", second.Code, second.Body.String())
	}
	if got := decodeUploadAccepted(t, second); got != 11 {
		t.Fatalf("second accepted = %d, want 11", got)
	}

	gap := httptest.NewRecorder()
	server.handleFSUpload(gap, uploadRequest("/local/a.bin", 3, "x", "op-up-gap"))
	if gap.Code != http.StatusConflict {
		t.Fatalf("gap status = %d body=%s", gap.Code, gap.Body.String())
	}
	var envelope struct {
		Error struct {
			Code    ErrorCode      `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(gap.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode gap envelope: %v", err)
	}
	if envelope.Error.Code != CodeUploadOffsetMismatch {
		t.Fatalf("gap code = %q, want %q", envelope.Error.Code, CodeUploadOffsetMismatch)
	}
	if accepted, ok := envelope.Error.Details["accepted"].(float64); !ok || int64(accepted) != 11 {
		t.Fatalf("gap accepted = %#v, want 11", envelope.Error.Details["accepted"])
	}
	if stub.writes != 2 {
		t.Fatalf("writes = %d, want 2 (gap must not write)", stub.writes)
	}

	commit := httptest.NewRecorder()
	commitReq := httptest.NewRequest(http.MethodPost, "/v1/fs/upload/commit?path=/local/a.bin&wait=true", nil)
	server.handleFSUploadCommit(commit, commitReq)
	if commit.Code != http.StatusOK {
		t.Fatalf("commit status = %d body=%s", commit.Code, commit.Body.String())
	}
	var result FSUploadResult
	if err := json.Unmarshal(commit.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode commit: %v", err)
	}
	if result.Size != 11 || result.Pending {
		t.Fatalf("commit result = %#v, want size 11 pending false", result)
	}
	if stub.flushes != 1 {
		t.Fatalf("flushes = %d, want 1", stub.flushes)
	}

	status := httptest.NewRecorder()
	statusReq := httptest.NewRequest(http.MethodGet, "/v1/fs/upload/status?path=/local/a.bin", nil)
	server.handleFSUploadStatus(status, statusReq)
	if status.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", status.Code, status.Body.String())
	}
	var view FSUploadStatus
	if err := json.Unmarshal(status.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if view.Size != 11 {
		t.Fatalf("status size = %d, want 11", view.Size)
	}
}

func TestFSUploadChunkReplayDoesNotWriteTwice(t *testing.T) {
	stub := &fsStub{}
	server, _ := newDurableFSTestServer(t, stub)

	first := httptest.NewRecorder()
	server.handleFSUpload(first, uploadRequest("/local/b.bin", 0, "abc", "op-replay"))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d body=%s", first.Code, first.Body.String())
	}

	retry := httptest.NewRecorder()
	server.handleFSUpload(retry, uploadRequest("/local/b.bin", 0, "abc", "op-replay"))
	if retry.Code != http.StatusOK {
		t.Fatalf("retry status = %d body=%s", retry.Code, retry.Body.String())
	}
	if got := decodeUploadAccepted(t, retry); got != 3 {
		t.Fatalf("replay accepted = %d, want 3", got)
	}
	if stub.writes != 1 || stub.creates != 1 {
		t.Fatalf("writes/creates = %d/%d, want 1/1", stub.writes, stub.creates)
	}
}

func TestFSUploadChunkOffsetAgainstMissingFile(t *testing.T) {
	stub := &fsStub{statErr: drive.ErrNotFound, statErrPath: "/local/missing.bin"}
	server, _ := newDurableFSTestServer(t, stub)

	recorder := httptest.NewRecorder()
	server.handleFSUpload(recorder, uploadRequest("/local/missing.bin", 3, "x", "op-missing"))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	if stub.writes != 0 {
		t.Fatalf("writes = %d, want 0", stub.writes)
	}
}

func TestFSUploadParserRejectsMissingOffset(t *testing.T) {
	server, _ := newDurableFSTestServer(t, &fsStub{})
	recorder := httptest.NewRecorder()
	server.handleFSUpload(recorder, httptest.NewRequest(http.MethodPost, "/v1/fs/upload?path=/local/a", strings.NewReader("x")))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestFSUploadStatusReportsPending(t *testing.T) {
	stub := &fsStub{
		sizes:         map[string]int64{"/local/p.bin": 4},
		pendingUpload: []vfs.PendingUpload{{Path: "/local/p.bin"}},
	}
	server, _ := newDurableFSTestServer(t, stub)
	recorder := httptest.NewRecorder()
	server.handleFSUploadStatus(recorder, httptest.NewRequest(http.MethodGet, "/v1/fs/upload/status?path=/local/p.bin", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var view FSUploadStatus
	if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Size != 4 || !view.Pending {
		t.Fatalf("view = %#v, want size 4 pending true", view)
	}
}

func TestFSUploadRoutesAreRegistered(t *testing.T) {
	server, _ := newDurableFSTestServer(t, &fsStub{})
	mux := server.routes()

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, uploadRequest("/local/c.bin", 0, "abc", "op-route"))
	if recorder.Code != http.StatusOK {
		t.Fatalf("upload through mux = %d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestRecoverOperationsClassifiesUploadChunk(t *testing.T) {
	sum := sha256.Sum256([]byte("abc"))
	digest := hex.EncodeToString(sum[:])
	offset := int64(0)
	intent, err := json.Marshal(mutationIntent{
		Kind:          "upload",
		Mount:         "local",
		Path:          "/local/r.bin",
		Offset:        &offset,
		Length:        3,
		ContentSHA256: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	stub := &fsStub{sizes: map[string]int64{"/local/r.bin": 3}}
	server, store := newDurableFSTestServer(t, stub)
	if _, err := store.Begin("op-upload-recover", "sha256:op-upload-recover", OperationRecord{
		Kind:   "upload",
		Mount:  "local",
		Path:   "/local/r.bin",
		Intent: intent,
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := store.Load("op-upload-recover")
	if err != nil || rec == nil {
		t.Fatalf("load record: %v", err)
	}
	if err := store.MarkStarted(rec); err != nil {
		t.Fatal(err)
	}
	if err := server.RecoverOperations(context.Background()); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.Load("op-upload-recover")
	if err != nil || recovered == nil {
		t.Fatalf("load recovered: %v", err)
	}
	if recovered.State != OperationStateCompleted {
		t.Fatalf("state = %q, want completed", recovered.State)
	}
}
