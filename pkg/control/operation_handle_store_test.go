package control

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newHandleStoreForTest(t *testing.T, now func() time.Time) (*OperationHandleStore, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := newOperationHandleStore(dir, now)
	if err != nil {
		t.Fatalf("newOperationHandleStore: %v", err)
	}
	return store, dir
}

func handleBuilder(kind, request string) func() (OperationHandle, error) {
	return func() (OperationHandle, error) {
		return OperationHandle{
			Kind:    kind,
			Request: json.RawMessage(request),
		}, nil
	}
}

func TestOperationHandleStoreRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	store, dir := newHandleStoreForTest(t, func() time.Time { return now })

	handle, replayed, err := store.CreateOrLoad("op-1", "sha256:aaa", handleBuilder("remove", `{"path":"/local/dir","recursive":true}`))
	if err != nil {
		t.Fatalf("CreateOrLoad: %v", err)
	}
	if replayed {
		t.Fatal("first create reported replayed")
	}
	if handle.Schema != OperationHandleSchema || handle.OperationID != "op-1" || handle.Revision != 1 {
		t.Fatalf("unexpected initial handle: %+v", handle)
	}
	if handle.State != OperationHandleQueued || handle.FinishedAt != nil {
		t.Fatalf("unexpected initial state: %+v", handle)
	}

	loaded, err := store.Load("op-1")
	if err != nil || loaded == nil {
		t.Fatalf("Load: %v %v", loaded, err)
	}
	if string(loaded.Request) != `{"path":"/local/dir","recursive":true}` || loaded.Kind != "remove" {
		t.Fatalf("request not preserved: %+v", loaded)
	}

	now = now.Add(time.Minute)
	loaded.State = OperationHandleRunning
	loaded.Progress = OperationProgress{ItemsTotal: 3, ItemsDone: 1, CurrentPath: "/local/dir/a"}
	if err := store.Update(loaded); err != nil {
		t.Fatalf("Update running: %v", err)
	}
	loaded, _ = store.Load("op-1")
	if loaded.Revision != 2 || loaded.State != OperationHandleRunning || loaded.Progress.ItemsDone != 1 {
		t.Fatalf("unexpected running handle: %+v", loaded)
	}
	if loaded.FinishedAt != nil {
		t.Fatal("running handle has FinishedAt")
	}

	now = now.Add(time.Minute)
	loaded.State = OperationHandleSucceeded
	loaded.Result = &OperationHandleResult{Status: "succeeded", Succeeded: 3}
	if err := store.Update(loaded); err != nil {
		t.Fatalf("Update terminal: %v", err)
	}
	loaded, _ = store.Load("op-1")
	if loaded.Revision != 3 || loaded.FinishedAt == nil || loaded.Result == nil {
		t.Fatalf("unexpected terminal handle: %+v", loaded)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}

func TestOperationHandleStoreReplayAndConflict(t *testing.T) {
	store, _ := newHandleStoreForTest(t, time.Now)

	first, replayed, err := store.CreateOrLoad("op-2", "sha256:fp-2", handleBuilder("copy", `{"source":"/local/a","destination":"/local/b"}`))
	if err != nil || replayed {
		t.Fatalf("first CreateOrLoad: %v replayed=%v", err, replayed)
	}

	replay, replayed, err := store.CreateOrLoad("op-2", "sha256:fp-2", handleBuilder("copy", `{}`))
	if err != nil {
		t.Fatalf("replay CreateOrLoad: %v", err)
	}
	if !replayed {
		t.Fatal("same fingerprint was not reported as replay")
	}
	if replay.Revision != first.Revision || string(replay.Request) != string(first.Request) {
		t.Fatalf("replay changed the record: %+v", replay)
	}

	if _, _, err := store.CreateOrLoad("op-2", "sha256:other", handleBuilder("copy", `{}`)); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("different fingerprint error = %v, want ErrOperationConflict", err)
	}
}

func TestOperationHandleStoreValidatesInputs(t *testing.T) {
	store, _ := newHandleStoreForTest(t, time.Now)

	if _, _, err := store.CreateOrLoad("bad/id", "sha256:fp", handleBuilder("remove", `{}`)); err == nil {
		t.Fatal("invalid operation id was accepted")
	}
	if _, _, err := store.CreateOrLoad("op-3", "  ", handleBuilder("remove", `{}`)); err == nil {
		t.Fatal("empty fingerprint was accepted")
	}
	if _, err := store.Load("bad/id"); err == nil {
		t.Fatal("Load accepted an invalid id")
	}
}

func TestOperationHandleStoreMalformedRecords(t *testing.T) {
	store, dir := newHandleStoreForTest(t, time.Now)

	if err := os.WriteFile(filepath.Join(dir, "op-bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("op-bad"); err == nil {
		t.Fatal("Load accepted a malformed record")
	}

	valid, _, err := store.CreateOrLoad("op-good", "sha256:fp", handleBuilder("remove", `{}`))
	if err != nil {
		t.Fatalf("CreateOrLoad: %v", err)
	}
	_ = valid

	listed, err := store.List(nil)
	if err != nil {
		t.Fatalf("List with a corrupt record: %v", err)
	}
	if len(listed) != 1 || listed[0].OperationID != "op-good" {
		t.Fatalf("List = %+v, want only op-good", listed)
	}
	warnings := store.Warnings()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "op-bad") {
		t.Fatalf("warnings = %v, want op-bad quarantine", warnings)
	}
	quarantined, err := os.ReadDir(filepath.Join(dir, "quarantine"))
	if err != nil || len(quarantined) != 1 {
		t.Fatalf("quarantine dir = %v, err=%v", quarantined, err)
	}
}

func seedTerminalHandle(t *testing.T, store *OperationHandleStore, id string, state OperationHandleState, updatedAt time.Time) {
	t.Helper()
	handle, _, err := store.CreateOrLoad(id, "sha256:"+id, handleBuilder("remove", `{}`))
	if err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
	handle.State = state
	handle.UpdatedAt = updatedAt
	handle.CreatedAt = updatedAt
	handle.FinishedAt = &updatedAt
	if err := store.write(handle); err != nil {
		t.Fatalf("seed write %s: %v", id, err)
	}
}

func TestOperationHandleStoreRetention(t *testing.T) {
	oldRetention, oldMax := operationHandleRetention, operationHandleMaxTerminal
	operationHandleRetention = 24 * time.Hour
	operationHandleMaxTerminal = 2
	defer func() {
		operationHandleRetention, operationHandleMaxTerminal = oldRetention, oldMax
	}()

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	store, _ := newHandleStoreForTest(t, func() time.Time { return now })

	seedTerminalHandle(t, store, "op-old", OperationHandleSucceeded, now.Add(-48*time.Hour))
	seedTerminalHandle(t, store, "op-recent-1", OperationHandleSucceeded, now.Add(-3*time.Hour))
	seedTerminalHandle(t, store, "op-recent-2", OperationHandleSucceeded, now.Add(-2*time.Hour))
	seedTerminalHandle(t, store, "op-recent-3", OperationHandleSucceeded, now.Add(-time.Hour))
	seedTerminalHandle(t, store, "op-running", OperationHandleRunning, now.Add(-48*time.Hour))
	seedTerminalHandle(t, store, "op-interrupted", OperationHandleInterrupted, now.Add(-48*time.Hour))

	if err := store.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}

	for id, want := range map[string]bool{
		"op-old":         false,
		"op-recent-1":    false, // oldest retained terminal beyond the cap
		"op-recent-2":    true,
		"op-recent-3":    true,
		"op-running":     true,
		"op-interrupted": true,
	} {
		loaded, err := store.Load(id)
		if err != nil {
			t.Fatalf("Load %s: %v", id, err)
		}
		if got := loaded != nil; got != want {
			t.Fatalf("Load %s present = %v, want %v", id, got, want)
		}
	}
}
