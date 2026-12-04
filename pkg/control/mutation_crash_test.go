//go:build !windows

package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// This file is the crash-recovery harness for write operations (P0 task 0.2).
//
// It runs a real control server in a re-executed test-binary child process and
// kills that child with SIGKILL at a chosen point around a filesystem
// mutation. A second child then retries the same operation ID against the same
// state directory. The harness records every remote effect in an fsync'ed log,
// so the parent can assert that the retry replayed the recorded result instead
// of executing the mutation a second time.
//
// The matrix runs by default now that durable operation records exist (P0
// task 0.3): every crash point must either replay the recorded result or
// surface a reconciliation-required outcome, never repeat the write.
const (
	crashHarnessEnv = "QRYPT_TEST_CRASH_HARNESS"
	crashHelperEnv  = "QRYPT_TEST_MUTATION_HELPER"
	crashPointEnv   = "QRYPT_TEST_MUTATION_CRASH"
	crashOpEnv      = "QRYPT_TEST_MUTATION_OP"
	crashLogEnv     = "QRYPT_TEST_MUTATION_EFFECTS"
	crashSocketEnv  = "QRYPT_TEST_MUTATION_SOCKET"
	crashReadyEnv   = "QRYPT_TEST_MUTATION_READY"
	crashStoreEnv   = "QRYPT_TEST_MUTATION_STORE"
	crashAtEnv      = "QRYPT_TEST_CRASH_AT"
)

// TestMutationCrashHelper is the child-process entry point; it is skipped in
// normal test runs because the parent sets crashHelperEnv only for the child.
func TestMutationCrashHelper(t *testing.T) {
	if os.Getenv(crashHelperEnv) != "1" {
		t.Skip("crash harness child process")
	}
	effects, err := os.OpenFile(os.Getenv(crashLogEnv), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open effects log: %v", err)
	}
	defer effects.Close()
	fs := &crashFS{
		fsStub:  &fsStub{},
		effects: effects,
		point:   os.Getenv(crashPointEnv),
		op:      os.Getenv(crashOpEnv),
	}
	if err := fs.loadEffects(); err != nil {
		t.Fatalf("load effects: %v", err)
	}
	server, err := NewCommandServer(os.Getenv(crashSocketEnv), stubController{})
	if err != nil {
		t.Fatalf("new command server: %v", err)
	}
	server.SetFSService(fs)
	if dir := os.Getenv(crashStoreEnv); dir != "" {
		store, err := OpenOperationStore(dir)
		if err != nil {
			t.Fatalf("open operation store: %v", err)
		}
		server.SetOperationStore(store)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := server.Start(ctx); err != nil {
		t.Fatalf("start command server: %v", err)
	}
	if err := server.RecoverOperations(ctx); err != nil {
		t.Fatalf("recover operations: %v", err)
	}
	if err := os.WriteFile(os.Getenv(crashReadyEnv), []byte("ready"), 0o600); err != nil {
		t.Fatalf("write ready file: %v", err)
	}
	<-ctx.Done()
}

// stubController satisfies CommandService; the crash harness only exercises
// the filesystem data plane.
type stubController struct{}

func (stubController) CancelTask(context.Context, string) error { return errors.New("unsupported") }
func (stubController) RetryTask(context.Context, string) error  { return errors.New("unsupported") }

// crashFS wraps the regular filesystem stub. The configured operation applies
// its effect and then records it in an fsync'ed log; depending on point it
// either dies before the effect ("before") or right after it ("after").
type crashFS struct {
	*fsStub
	effects *os.File
	point   string
	op      string
	applied map[string]bool
}

// loadEffects reconstructs which operations reached the fake backend before a
// previous child died, so recovery classification observes the same state a
// real backend would expose.
func (c *crashFS) loadEffects() error {
	c.applied = make(map[string]bool)
	data, err := os.ReadFile(c.effects.Name())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			c.applied[line] = true
		}
	}
	return nil
}

func (c *crashFS) Stat(ctx context.Context, path string) (FSEntry, error) {
	switch path {
	case "/local/crash-dir":
		if !c.applied["mkdir"] {
			return FSEntry{}, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
		}
	case "/local/crash-file":
		if c.applied["remove"] {
			return FSEntry{}, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
		}
		if c.applied["truncate"] {
			return FSEntry{Name: "file", Path: path, Size: 0}, nil
		}
	case "/local/crash-src":
		if c.applied["rename"] {
			return FSEntry{}, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
		}
	case "/local/crash-dst":
		if !c.applied["rename"] {
			return FSEntry{}, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
		}
	case "/local/crash-put":
		if !c.applied["write"] {
			return FSEntry{}, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
		}
		return FSEntry{Name: "crash-put", Path: path, Size: int64(len("payload"))}, nil
	}
	return c.fsStub.Stat(ctx, path)
}

func (c *crashFS) record(op string) {
	if c.applied == nil {
		c.applied = make(map[string]bool)
	}
	c.applied[op] = true
	if c.op != op {
		return
	}
	if _, err := fmt.Fprintln(c.effects, op); err != nil {
		panic("crash harness: write effect: " + err.Error())
	}
	if err := c.effects.Sync(); err != nil {
		panic("crash harness: sync effect: " + err.Error())
	}
}

func (c *crashFS) before(op string) {
	if c.op == op && c.point == "before" {
		killSelf()
	}
}

// after records every applied effect, so the parent can count them across both
// children; only the configured crash point kills the process.
func (c *crashFS) after(op string) {
	c.record(op)
	if c.op == op && c.point == "after" {
		killSelf()
	}
}

func killSelf() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {} // SIGKILL is asynchronous; never return after asking for it.
}

func (c *crashFS) Mkdir(ctx context.Context, path string) (FSEntry, error) {
	c.before("mkdir")
	entry, err := c.fsStub.Mkdir(ctx, path)
	c.after("mkdir")
	return entry, err
}

func (c *crashFS) Remove(ctx context.Context, path string, dir bool) error {
	c.before("remove")
	err := c.fsStub.Remove(ctx, path, dir)
	c.after("remove")
	return err
}

func (c *crashFS) Rename(ctx context.Context, source, destination string) error {
	c.before("rename")
	err := c.fsStub.Rename(ctx, source, destination)
	c.after("rename")
	return err
}

func (c *crashFS) Truncate(ctx context.Context, path string, size int64) error {
	c.before("truncate")
	err := c.fsStub.Truncate(ctx, path, size)
	c.after("truncate")
	return err
}

func (c *crashFS) WriteAt(ctx context.Context, path string, offset int64, data []byte) (int, error) {
	c.before("write")
	n, err := c.fsStub.WriteAt(ctx, path, offset, data)
	c.after("write")
	return n, err
}

// ReadStream mirrors recorded chunk effects so recovery classification can
// verify an upload chunk's byte-range digest after a restart.
func (c *crashFS) ReadStream(ctx context.Context, path string, offset, size int64, raw bool) (io.ReadCloser, error) {
	if path == "/local/crash-put" {
		if !c.applied["write"] {
			return nil, fmt.Errorf("%w: %s", drive.ErrNotFound, path)
		}
		return io.NopCloser(strings.NewReader("payload")), nil
	}
	return c.fsStub.ReadStream(ctx, path, offset, size, raw)
}

func (c *crashFS) Flush(ctx context.Context, path string) error {
	c.before("flush")
	err := c.fsStub.Flush(ctx, path)
	c.after("flush")
	return err
}

// mutationCase names one write operation and how to issue it.
type mutationCase struct {
	name string
	op   string
	call func(ctx context.Context, c *Client) error
}

func crashMutationCases() []mutationCase {
	return []mutationCase{
		{name: "mkdir", op: "mkdir", call: func(ctx context.Context, c *Client) error {
			_, err := c.FSMkdir(ctx, "/local/crash-dir")
			return err
		}},
		{name: "remove", op: "remove", call: func(ctx context.Context, c *Client) error {
			return c.FSRemove(ctx, "/local/crash-file", false)
		}},
		{name: "rename", op: "rename", call: func(ctx context.Context, c *Client) error {
			return c.FSRename(ctx, "/local/crash-src", "/local/crash-dst")
		}},
		{name: "truncate", op: "truncate", call: func(ctx context.Context, c *Client) error {
			return c.FSTruncate(ctx, "/local/crash-file", 0)
		}},
		// upload is one chunk request: the durable intent covers the byte
		// range, and the crash point sits on the remote write. A restart
		// verifies the recorded range digest instead of rewriting it.
		{name: "upload", op: "write", call: func(ctx context.Context, c *Client) error {
			_, err := c.FSUploadChunk(ctx, "/local/crash-put", 0, []byte("payload"))
			return err
		}},
	}
}

// crashHarness runs one child at a time against a short state directory.
type crashHarness struct {
	t        *testing.T
	dir      string
	name     string
	socket   string
	log      string
	storeDir string
	cmd      *exec.Cmd
	stop     sync.Once
}

func newCrashHarness(t *testing.T, name string) *crashHarness {
	t.Helper()
	// Keep the unix socket path short: sun_path is limited to 104 bytes on
	// macOS, and t.TempDir() is usually too long.
	dir, err := os.MkdirTemp("", "qrypt-crash-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &crashHarness{
		t:        t,
		dir:      dir,
		name:     name,
		socket:   filepath.Join(dir, name+".sock"),
		log:      filepath.Join(dir, "effects.log"),
		storeDir: filepath.Join(dir, "operations"),
	}
}

func (h *crashHarness) start(point, op string) *Client {
	return h.startWithCrashAt(point, op, "")
}

func (h *crashHarness) startWithCrashAt(point, op, crashAt string) *Client {
	h.t.Helper()
	ready := filepath.Join(h.dir, h.name+".ready")
	_ = os.Remove(ready)
	cmd := exec.Command(os.Args[0], "-test.run=^TestMutationCrashHelper$")
	cmd.Env = append(os.Environ(),
		crashHelperEnv+"=1",
		crashSocketEnv+"="+h.socket,
		crashReadyEnv+"="+ready,
		crashLogEnv+"="+h.log,
		crashPointEnv+"="+point,
		crashOpEnv+"="+op,
		crashStoreEnv+"="+h.storeDir,
		// The child is the only place crash injection may fire.
		crashHarnessEnv+"=1",
	)
	if crashAt != "" {
		cmd.Env = append(cmd.Env, crashAtEnv+"="+crashAt)
	}
	// Hand the child a real file instead of a bytes.Buffer: os/exec then
	// passes the descriptor straight through and spawns no pipe-copy
	// goroutines that could outlive a killed child and trip goleak.
	outputPath := filepath.Join(h.dir, h.name+"-helper.out")
	output, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		h.t.Fatalf("open helper output: %v", err)
	}
	h.t.Cleanup(func() { _ = output.Close() })
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		h.t.Fatalf("start helper: %v", err)
	}
	h.cmd = cmd
	h.t.Cleanup(func() {
		h.stop.Do(func() {
			_ = cmd.Process.Kill()
			// Wait (not Process.Wait) drains the stdout/stderr copy
			// goroutines, so goleak sees a clean test process.
			_ = cmd.Wait()
		})
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			logged, _ := os.ReadFile(outputPath)
			h.t.Fatalf("helper did not become ready: %s", logged)
		}
		time.Sleep(10 * time.Millisecond)
	}
	client, err := NewClient(h.socket)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { client.CloseIdleConnections() })
	return client
}

// waitKilled blocks until the current child has been killed by SIGKILL.
func (h *crashHarness) waitKilled() {
	h.t.Helper()
	done := make(chan error, 1)
	go func() { done <- h.cmd.Wait() }()
	select {
	case err := <-done:
		h.stop.Do(func() {}) // Wait already reaped the process.
		if err == nil {
			h.t.Fatalf("helper exited without a crash")
		}
		if sig, ok := err.(*exec.ExitError); !ok || sig.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			h.t.Fatalf("helper exit error = %v, want SIGKILL", err)
		}
	case <-time.After(10 * time.Second):
		h.t.Fatal("helper still running after the crash trigger")
	}
}

func (h *crashHarness) effectCount(op string) int {
	h.t.Helper()
	data, err := os.ReadFile(h.log)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		h.t.Fatal(err)
	}
	return strings.Count(string(data), op+"\n")
}

// TestMutationRetryAfterCrashReplays is the crash-point matrix: retry the same
// operation ID after a SIGKILL and assert the remote effect happened once.
func TestMutationRetryAfterCrashReplays(t *testing.T) {
	for _, tc := range crashMutationCases() {
		t.Run(tc.name, func(t *testing.T) {
			h := newCrashHarness(t, tc.name)
			client := h.start("after", tc.op)
			ctx := WithOperationID(context.Background(), "operation-"+tc.name)
			if err := tc.call(ctx, client); err == nil {
				t.Fatal("first attempt unexpectedly succeeded across a crash")
			}
			h.waitKilled()

			retry := h.start("", tc.op)
			if err := tc.call(ctx, retry); err != nil {
				t.Fatalf("retry with the same operation ID failed: %v", err)
			}
			if got := h.effectCount(tc.op); got != 1 {
				t.Fatalf("remote effects after retry = %d, want 1 (the retry must not repeat the write)", got)
			}
		})
	}
}

// TestMutationRetryBeforeCrashIsSafe covers the other side of the matrix: a
// crash before the remote effect leaves no object, and because absence after
// the started marker cannot be proven, the restart surfaces the operation as
// visible reconciliation_required rather than silently repeating it.
func TestMutationRetryBeforeCrashIsSafe(t *testing.T) {
	h := newCrashHarness(t, "mkdir-before")
	client := h.start("before", "mkdir")
	ctx := WithOperationID(context.Background(), "operation-before")
	if _, err := client.FSMkdir(ctx, "/local/crash-dir"); err == nil {
		t.Fatal("mkdir unexpectedly succeeded across a crash")
	}
	h.waitKilled()

	retry := h.start("", "mkdir")
	_, err := retry.FSMkdir(ctx, "/local/crash-dir")
	if err == nil || !strings.Contains(err.Error(), "outcome_unknown") {
		t.Fatalf("retry error = %v, want outcome_unknown", err)
	}
	if got := h.effectCount("mkdir"); got != 0 {
		t.Fatalf("remote effects after retry = %d, want 0", got)
	}
}

// TestMutationCrashPointMatrix covers crashes at the durable-record boundaries:
// before the remote call (intent), after the started marker, after the remote
// effect, and after the result is recorded. A restart must classify the record
// without re-executing the write.
func TestMutationCrashPointMatrix(t *testing.T) {
	cases := []struct {
		name       string
		crashAt    string
		wantErr    bool
		wantState  string
		wantEffect int
	}{
		{name: "intent-written", crashAt: "intent_written", wantState: OperationStateCompleted, wantEffect: 1},
		{name: "started-written", crashAt: "started_written", wantErr: true, wantState: OperationStateReconciliationRequired},
		{name: "remote-returned", crashAt: "remote_returned", wantState: OperationStateCompleted, wantEffect: 1},
		{name: "result-written", crashAt: "result_written", wantState: OperationStateCompleted, wantEffect: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCrashHarness(t, tc.name)
			client := h.startWithCrashAt("", "mkdir", tc.crashAt)
			ctx := WithOperationID(context.Background(), "operation-"+tc.name)
			if _, err := client.FSMkdir(ctx, "/local/crash-dir"); err == nil {
				t.Fatal("mkdir unexpectedly succeeded across the crash point")
			}
			h.waitKilled()

			retry := h.start("", "mkdir")
			_, err := retry.FSMkdir(ctx, "/local/crash-dir")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "outcome_unknown") {
					t.Fatalf("retry error = %v, want outcome_unknown", err)
				}
			} else if err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			if got := h.effectCount("mkdir"); got != tc.wantEffect {
				t.Fatalf("remote effects = %d, want %d", got, tc.wantEffect)
			}
			store, err := OpenOperationStore(h.storeDir)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			rec, err := store.Load("operation-" + tc.name)
			if err != nil || rec == nil {
				t.Fatalf("load record: rec=%v err=%v", rec, err)
			}
			if rec.State != tc.wantState {
				t.Fatalf("record state = %q, want %q", rec.State, tc.wantState)
			}
		})
	}
}
