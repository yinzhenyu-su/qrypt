package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/config"
	"github.com/yinzhenyu/qrypt/pkg/control"
	corepkg "github.com/yinzhenyu/qrypt/pkg/core"
)

// TestFsDetachedRemoveAndCopy exercises the detached CLI paths end to end: the
// command returns a durable operation handle, the Core finishes the work in the
// background, and the terminal handle reports the outcome.
func TestFsDetachedRemoveAndCopy(t *testing.T) {
	base, err := os.MkdirTemp("", "qrypt-fs-detach-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	configPath, workDir := writeCoreServeTestConfig(t, base)
	startCoreServeForTest(t, configPath)

	if _, err := executeRoot(t, "fs", "mkdir", "/local/src", "--config", configPath); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	local := filepath.Join(workDir, "local.txt")
	if err := os.WriteFile(local, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := executeRoot(t, "fs", "put", local, "/local/src/a.txt", "--config", configPath); err != nil {
		t.Fatalf("put: %v", err)
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := corepkg.ControlSocketPath(cfg, corepkg.RuntimeLayout{RunDir: corepkg.RuntimeRunDir(configPath, cfg)})
	client, err := control.NewClient(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	ctx := context.Background()

	out, err := executeRoot(t, "fs", "rm", "/local/src", "--detach", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("detached rm: %v (out=%s)", err, out)
	}
	var view control.OperationHandleView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("decode handle: %v (out=%s)", err, out)
	}
	if view.OperationID == "" || view.Kind != "remove" {
		t.Fatalf("handle = %+v", view)
	}
	wait, err := client.OperationHandleWait(ctx, view.OperationID, 15*time.Second)
	if err != nil {
		t.Fatalf("wait remove: %v", err)
	}
	if wait.TimedOut || wait.State != control.OperationHandleSucceeded {
		t.Fatalf("remove wait = %+v", wait)
	}
	out, _ = executeRoot(t, "fs", "list", "/local", "--config", configPath)
	if strings.Contains(out, "src") {
		t.Fatalf("removed directory still listed: %s", out)
	}

	if _, err := executeRoot(t, "fs", "mkdir", "/local/csrc", "--config", configPath); err != nil {
		t.Fatalf("mkdir csrc: %v", err)
	}
	if _, err := executeRoot(t, "fs", "put", local, "/local/csrc/b.txt", "--config", configPath); err != nil {
		t.Fatalf("put csrc: %v", err)
	}
	out, err = executeRoot(t, "fs", "cp", "-r", "/local/csrc", "/local/cdst", "--detach", "--json", "--config", configPath)
	if err != nil {
		t.Fatalf("detached cp: %v (out=%s)", err, out)
	}
	view = control.OperationHandleView{}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("decode copy handle: %v (out=%s)", err, out)
	}
	if view.Kind != "copy" {
		t.Fatalf("copy handle = %+v", view)
	}
	wait, err = client.OperationHandleWait(ctx, view.OperationID, 15*time.Second)
	if err != nil {
		t.Fatalf("wait copy: %v", err)
	}
	if wait.TimedOut || wait.State != control.OperationHandleSucceeded {
		t.Fatalf("copy wait = %+v", wait)
	}
	out, _ = executeRoot(t, "fs", "list", "/local", "--config", configPath)
	if !strings.Contains(out, "cdst") {
		t.Fatalf("copied directory missing: %s", out)
	}

	// --detach requires a recursive directory operation.
	if _, err := executeRoot(t, "fs", "rm", local, "--detach", "--config", configPath); err == nil {
		t.Fatal("detached file remove must be rejected")
	}
}
