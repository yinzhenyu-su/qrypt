package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/control"
	syncpkg "github.com/yinzhenyu/qrypt/pkg/syncer"
)

func TestParseSyncTargetRejectsLocalPaths(t *testing.T) {
	for _, raw := range []string{"", "relative/dir", "~/x", "C:/tmp"} {
		if _, err := parseSyncTarget(raw); !errors.Is(err, control.ErrSyncRequiresVirtualPaths) {
			t.Fatalf("parseSyncTarget(%q) err = %v, want ErrSyncRequiresVirtualPaths", raw, err)
		}
	}
	target, err := parseSyncTarget("/loc/a/b")
	if err != nil {
		t.Fatal(err)
	}
	if target.VFSPath != "/loc/a/b" || target.MountName != "loc" {
		t.Fatalf("target = %+v", target)
	}
}

func TestCoreSyncDryRunReportsPlan(t *testing.T) {
	c, _, service, remote := newLongOperationTestCore(t)
	if err := os.MkdirAll(filepath.Join(remote, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "src", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := service.SyncDryRun(context.Background(), control.LongOperationRequest{
		Kind:        "sync",
		Path:        "/src",
		Destination: "/dst",
	})
	if err != nil {
		t.Fatal(err)
	}
	var result syncpkg.Result
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if !result.DryRun || result.Summary.Adds != 1 {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(remote, "dst")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote dst: err=%v", err)
	}
	_ = c
}

func TestCoreSyncOperationCopiesFiles(t *testing.T) {
	_, store, service, remote := newLongOperationTestCore(t)
	if err := os.MkdirAll(filepath.Join(remote, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "src", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	handle := createLongOperationHandle(t, store, "op-sync", "sync", "fp-sync")
	req := control.LongOperationRequest{Kind: "sync", Path: "/src", Destination: "/dst"}
	if err := service.StartOperation(context.Background(), store, handle, req); err != nil {
		t.Fatal(err)
	}
	done := waitHandleState(t, store, "op-sync", control.OperationHandleSucceeded, control.OperationHandlePartialFail, control.OperationHandleFailed)
	if done.State != control.OperationHandleSucceeded {
		t.Fatalf("state = %s error=%+v", done.State, done.Error)
	}
	body, err := os.ReadFile(filepath.Join(remote, "dst", "a.txt"))
	if err != nil || string(body) != "hello" {
		t.Fatalf("copied file = %q err=%v", body, err)
	}
	if done.Result == nil || len(done.Result.Data) == 0 {
		t.Fatalf("result missing data: %+v", done.Result)
	}
	var result syncpkg.Result
	if err := json.Unmarshal(done.Result.Data, &result); err != nil || !result.OK {
		t.Fatalf("result = %+v err=%v", result, err)
	}
}

func TestCoreSyncOperationRejectsLocalPath(t *testing.T) {
	_, store, service, _ := newLongOperationTestCore(t)
	handle := createLongOperationHandle(t, store, "op-sync-local", "sync", "fp-sync-local")
	req := control.LongOperationRequest{Kind: "sync", Path: "relative-src", Destination: "/dst"}
	err := service.StartOperation(context.Background(), store, handle, req)
	if !errors.Is(err, control.ErrSyncRequiresVirtualPaths) {
		t.Fatalf("err = %v, want ErrSyncRequiresVirtualPaths", err)
	}
}

func TestCoreSyncRecoveryWithoutSessionMarksInterrupted(t *testing.T) {
	_, store, service, _ := newLongOperationTestCore(t)
	handle := createLongOperationHandle(t, store, "op-sync-interrupted", "sync", "fp-sync-interrupted")
	handle.Request = json.RawMessage(`{"kind":"sync","path":"/src","destination":"/dst"}`)
	handle.State = control.OperationHandleRunning
	if err := store.Update(handle); err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverOperations(context.Background(), store); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.Load("op-sync-interrupted")
	if err != nil {
		t.Fatal(err)
	}
	if recovered.State != control.OperationHandleInterrupted {
		t.Fatalf("state = %s", recovered.State)
	}
	if recovered.Error == nil || recovered.Error.Code != "details_expired" {
		t.Fatalf("error = %+v", recovered.Error)
	}
}
