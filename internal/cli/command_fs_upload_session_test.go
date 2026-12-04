package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/config"
	"github.com/yinzhenyu/qrypt/pkg/control"
	corepkg "github.com/yinzhenyu/qrypt/pkg/core"
	"github.com/yinzhenyu/qrypt/pkg/fsclient"
)

// startCoreServeForTest starts an in-process resident Core for tests that need
// the control data plane directly rather than through the CLI commands.
func startCoreServeForTest(t *testing.T, configPath string) {
	t.Helper()
	serveRoot := NewRootCommand()
	var serveOut bytes.Buffer
	serveRoot.SetOut(&serveOut)
	serveRoot.SetErr(&serveOut)
	serveRoot.SetArgs([]string{"core", "serve", "--foreground", "--keep", "--config", configPath})
	done := make(chan error, 1)
	go func() { done <- serveRoot.Execute() }()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		_, _ = executeRoot(t, "core", "stop", "--force", "--config", configPath)
		<-done
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err := executeRoot(t, "core", "status", "--json", "--config", configPath)
		if err == nil && strings.Contains(out, `"state": "running"`) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("core did not become ready: err=%v out=%s serve=%s", err, out, serveOut.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestFsUploadSessionResumeAndOffsetGap exercises the resumable upload data
// plane the way fs put uses it: the client asks for the accepted size, resumes
// from there, commits, and a chunk at the wrong offset is rejected without
// writing.
func TestFsUploadSessionResumeAndOffsetGap(t *testing.T) {
	base, err := os.MkdirTemp("", "qrypt-fs-upload-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	configPath, _ := writeCoreServeTestConfig(t, base)
	startCoreServeForTest(t, configPath)

	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := corepkg.ControlSocketPath(cfg, corepkg.RuntimeLayout{RunDir: corepkg.RuntimeRunDir(configPath, cfg)})
	client, err := control.NewClient(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	coreFS := fsclient.New(client)

	payload := bytes.Repeat([]byte("resume-payload-"), 20000)
	path := "/local/resume.bin"
	ctx := control.WithOperationID(context.Background(), "resume-test-base")
	half := len(payload) / 2

	accepted, err := coreFS.Upload(ctx, path, 0, bytes.NewReader(payload[:half]))
	if err != nil {
		t.Fatalf("first segment: %v", err)
	}
	if accepted != int64(half) {
		t.Fatalf("first accepted = %d, want %d", accepted, half)
	}

	status, err := client.FSUploadStatus(ctx, path)
	if err != nil {
		t.Fatalf("upload status: %v", err)
	}
	if status.Size != int64(half) {
		t.Fatalf("status size = %d, want %d", status.Size, half)
	}

	accepted, err = coreFS.Upload(ctx, path, status.Size, bytes.NewReader(payload[half:]))
	if err != nil {
		t.Fatalf("resumed segment: %v", err)
	}
	if accepted != int64(len(payload)) {
		t.Fatalf("resumed accepted = %d, want %d", accepted, len(payload))
	}
	if err := coreFS.UploadCommit(ctx, path, true); err != nil {
		t.Fatalf("upload commit: %v", err)
	}

	rc, err := coreFS.Read(ctx, path, 0, int64(len(payload)))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	got, err := io.ReadAll(rc)
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close read: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("remote content = %d bytes, want %d matching the payload", len(got), len(payload))
	}

	// A chunk that does not continue at the accepted size must be rejected and
	// must not leave a record or write behind.
	if _, err := coreFS.Upload(control.WithOperationID(context.Background(), "resume-test-gap"), path, 5, bytes.NewReader([]byte("x"))); err == nil || !strings.Contains(err.Error(), "upload_offset_mismatch") {
		t.Fatalf("gap chunk error = %v, want upload_offset_mismatch", err)
	}
	status, err = client.FSUploadStatus(ctx, path)
	if err != nil {
		t.Fatalf("status after gap: %v", err)
	}
	if status.Size != int64(len(payload)) {
		t.Fatalf("size after gap = %d, want %d", status.Size, len(payload))
	}
	// The failed chunk must not be recorded as pending reconciliation work.
	listOut, err := executeRoot(t, "core", "ops", "list", "--json", "--config", configPath, "--state", "pending")
	if err != nil {
		t.Fatalf("ops list: %v", err)
	}
	var listed struct {
		Operations []struct {
			Kind string `json:"kind"`
			Path string `json:"path"`
		} `json:"operations"`
	}
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("decode ops list: %v (%s)", err, listOut)
	}
	for _, op := range listed.Operations {
		if op.Path == path {
			t.Fatalf("gap chunk left pending operation: %+v", op)
		}
	}
}
