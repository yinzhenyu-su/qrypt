package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/control"
	"github.com/yinzhenyu/qrypt/pkg/drivers/localfs"
	"github.com/yinzhenyu/qrypt/pkg/task"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

func newLongOperationTestCore(t *testing.T) (*Core, *control.OperationHandleStore, *coreOperationHandleService, string) {
	t.Helper()
	remote := t.TempDir()
	fs, err := vfs.New(localfs.New(remote), vfs.Options{StorageDir: filepath.Join(t.TempDir(), "cache"), UploadDelay: 10 * time.Millisecond, DeleteDelay: 10 * time.Millisecond, UploadWorkers: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer stopTestVFS(t, fs)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	fs.Start(ctx)
	c := newTestCore(t, fs)
	c.runtimeLayout.StateDir = t.TempDir()
	c.runtimeLayout.RootDir = t.TempDir()
	store, err := control.OpenOperationHandleStore(filepath.Join(c.runtimeLayout.StateDir, "operations-handles"))
	if err != nil {
		t.Fatal(err)
	}
	service := &coreOperationHandleService{core: c, ctx: context.Background()}
	return c, store, service, remote
}

func waitHandleState(t *testing.T, store *control.OperationHandleStore, id string, states ...control.OperationHandleState) *control.OperationHandle {
	t.Helper()
	wanted := make(map[control.OperationHandleState]bool, len(states))
	for _, state := range states {
		wanted[state] = true
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		handle, err := store.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		if handle != nil && wanted[handle.State] {
			return handle
		}
		time.Sleep(10 * time.Millisecond)
	}
	handle, _ := store.Load(id)
	t.Fatalf("handle %s did not reach %v, last=%+v", id, states, handle)
	return nil
}

func createLongOperationHandle(t *testing.T, store *control.OperationHandleStore, id, kind, fingerprint string) *control.OperationHandle {
	t.Helper()
	handle, replayed, err := store.CreateOrLoad(id, fingerprint, func() (control.OperationHandle, error) {
		return control.OperationHandle{Kind: kind}, nil
	})
	if err != nil || replayed {
		t.Fatalf("CreateOrLoad %s: %v replayed=%v", id, err, replayed)
	}
	return handle
}

func TestLongOperationRemoveFinishesHandle(t *testing.T) {
	c, store, service, remote := newLongOperationTestCore(t)
	if err := os.MkdirAll(filepath.Join(remote, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(remote, "dir", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	handle := createLongOperationHandle(t, store, "op-remove", "remove", "fp-remove")
	req := control.LongOperationRequest{Kind: "remove", Path: "/dir", Recursive: true}
	if err := service.StartOperation(context.Background(), store, handle, req); err != nil {
		t.Fatalf("StartOperation: %v", err)
	}
	done := waitHandleState(t, store, "op-remove", control.OperationHandleSucceeded, control.OperationHandlePartialFail, control.OperationHandleFailed)
	if done.State != control.OperationHandleSucceeded {
		t.Fatalf("handle = %+v, want succeeded", done)
	}
	if done.Result == nil || done.Result.Succeeded == 0 {
		t.Fatalf("result = %+v", done.Result)
	}
	if done.Progress.ItemsTotal == 0 || done.Progress.ItemsDone != done.Progress.ItemsTotal {
		t.Fatalf("progress = %+v", done.Progress)
	}
	if len(done.TaskIDs) != 1 {
		t.Fatalf("task ids = %v", done.TaskIDs)
	}
	if _, err := c.Stat(context.Background(), "/dir"); err == nil {
		t.Fatal("directory still visible after async remove")
	}
}

func TestLongOperationCopyFinishesHandle(t *testing.T) {
	_, store, service, remote := newLongOperationTestCore(t)
	if err := os.WriteFile(filepath.Join(remote, "source.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	handle := createLongOperationHandle(t, store, "op-copy", "copy", "fp-copy")
	req := control.LongOperationRequest{Kind: "copy", Path: "/source.txt", Destination: "/copied.txt", Recursive: true}
	if err := service.StartOperation(context.Background(), store, handle, req); err != nil {
		t.Fatalf("StartOperation: %v", err)
	}
	done := waitHandleState(t, store, "op-copy", control.OperationHandleSucceeded, control.OperationHandlePartialFail, control.OperationHandleFailed)
	if done.State != control.OperationHandleSucceeded {
		t.Fatalf("handle = %+v, want succeeded", done)
	}
	data, err := os.ReadFile(filepath.Join(remote, "copied.txt"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("copied data = %q err=%v", data, err)
	}
}

func TestLongOperationRecoveryWithoutRecordedTask(t *testing.T) {
	_, store, service, _ := newLongOperationTestCore(t)

	queued := createLongOperationHandle(t, store, "op-queued", "remove", "fp-queued")
	if err := service.RecoverOperations(context.Background(), store); err != nil {
		t.Fatalf("RecoverOperations: %v", err)
	}
	recovered, err := store.Load(queued.OperationID)
	if err != nil || recovered == nil {
		t.Fatalf("Load: %v %v", recovered, err)
	}
	if recovered.State != control.OperationHandleInterrupted || recovered.Error == nil || recovered.Error.Code != "operation_interrupted" {
		t.Fatalf("queued recovery = %+v", recovered)
	}

	running := createLongOperationHandle(t, store, "op-running", "remove", "fp-running")
	running.State = control.OperationHandleRunning
	running.TaskIDs = []string{"task-missing"}
	if err := store.Update(running); err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverOperations(context.Background(), store); err != nil {
		t.Fatalf("RecoverOperations running: %v", err)
	}
	recovered, _ = store.Load("op-running")
	if recovered.State != control.OperationHandleInterrupted || recovered.Error == nil || recovered.Error.Code != "details_expired" {
		t.Fatalf("running recovery = %+v", recovered)
	}

	// Recovery is idempotent: interrupted handles are not rewritten.
	revision := recovered.Revision
	if err := service.RecoverOperations(context.Background(), store); err != nil {
		t.Fatalf("second RecoverOperations: %v", err)
	}
	recovered, _ = store.Load("op-running")
	if recovered.Revision != revision || recovered.State != control.OperationHandleInterrupted {
		t.Fatalf("idempotent recovery = %+v revision=%d want %d", recovered, recovered.Revision, revision)
	}
}

func TestLongOperationRecoveryConvergesFromTerminalTask(t *testing.T) {
	c, store, service, remote := newLongOperationTestCore(t)
	if err := os.WriteFile(filepath.Join(remote, "done.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	created, err := c.CreateTask(context.Background(), task.Request{
		Type:  task.TypeDeleteBatch,
		Items: []task.Item{{Path: "/done.txt"}},
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	waitCoreTask(t, c, created.ID)

	handle := createLongOperationHandle(t, store, "op-converge", "remove", "fp-converge")
	handle.State = control.OperationHandleRunning
	handle.TaskIDs = []string{created.ID}
	if err := store.Update(handle); err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverOperations(context.Background(), store); err != nil {
		t.Fatalf("RecoverOperations: %v", err)
	}
	recovered, _ := store.Load("op-converge")
	if recovered.State != control.OperationHandleSucceeded || recovered.Result == nil {
		t.Fatalf("converged handle = %+v", recovered)
	}
}

func TestLongOperationCancelAfterTerminalIsIdempotent(t *testing.T) {
	_, store, service, _ := newLongOperationTestCore(t)
	handle := createLongOperationHandle(t, store, "op-cancel", "remove", "fp-cancel")
	handle.State = control.OperationHandleSucceeded
	handle.Result = &control.OperationHandleResult{Status: "succeeded", Succeeded: 1}
	if err := store.Update(handle); err != nil {
		t.Fatal(err)
	}
	current, _ := store.Load("op-cancel")
	revision := current.Revision
	if err := service.CancelOperation(context.Background(), store, current); err != nil {
		t.Fatalf("CancelOperation terminal: %v", err)
	}
	after, _ := store.Load("op-cancel")
	if after.State != control.OperationHandleSucceeded || after.Revision != revision {
		t.Fatalf("terminal cancel changed handle: %+v", after)
	}
}

func TestFinalizeHandleMapsTaskOutcomes(t *testing.T) {
	cases := []struct {
		name  string
		tasks []task.State
		want  control.OperationHandleState
	}{
		{"all succeeded", []task.State{task.StateSucceeded, task.StateSucceeded}, control.OperationHandleSucceeded},
		{"one failed", []task.State{task.StateSucceeded, task.StateFailed}, control.OperationHandlePartialFail},
		{"all failed", []task.State{task.StateFailed}, control.OperationHandleFailed},
		{"partial failed task", []task.State{task.StatePartialFailed}, control.OperationHandlePartialFail},
		{"all canceled", []task.State{task.StateCanceled}, control.OperationHandleCanceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handle := &control.OperationHandle{State: control.OperationHandleRunning}
			tasks := make([]task.Task, 0, len(tc.tasks))
			for _, state := range tc.tasks {
				tasks = append(tasks, task.Task{State: state})
			}
			finalizeHandle(handle, tasks)
			if handle.State != tc.want {
				t.Fatalf("state = %s, want %s", handle.State, tc.want)
			}
			if handle.Result == nil || handle.Result.Status != string(tc.want) {
				t.Fatalf("result = %+v", handle.Result)
			}
		})
	}
}
