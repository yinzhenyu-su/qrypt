package control

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newStoreForTest(t *testing.T) (*OperationStore, *time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	store, err := newOperationStore(t.TempDir(), func() time.Time { return now })
	if err != nil {
		t.Fatalf("newOperationStore: %v", err)
	}
	return store, &now
}

func beginTestOperation(t *testing.T, store *OperationStore, id string, fingerprint string) *OperationRecord {
	t.Helper()
	rec, err := store.Begin(id, fingerprint, OperationRecord{
		Kind:   "mkdir",
		Mount:  "loc",
		Path:   "/dir",
		Intent: json.RawMessage(`{"kind":"mkdir"}`),
	})
	if err != nil {
		t.Fatalf("Begin(%s): %v", id, err)
	}
	if rec.State != OperationStateIntent || rec.AttemptStarted {
		t.Fatalf("Begin(%s) state = %q started=%v, want intent/false", id, rec.State, rec.AttemptStarted)
	}
	return rec
}

func TestOperationStoreReplayLifecycle(t *testing.T) {
	store, _ := newStoreForTest(t)
	fp := OperationFingerprint("mkdir", "loc", "/dir")
	rec := beginTestOperation(t, store, "op-1", fp)

	if err := store.MarkStarted(rec); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	loaded, err := store.Load("op-1")
	if err != nil || loaded == nil {
		t.Fatalf("Load after start = %v, %v", loaded, err)
	}
	if loaded.State != OperationStateStarted || !loaded.AttemptStarted {
		t.Fatalf("loaded state = %q started=%v", loaded.State, loaded.AttemptStarted)
	}
	if loaded.StartedAt.IsZero() {
		t.Fatal("started_at was not recorded")
	}

	if _, err := store.Begin("op-1", fp, OperationRecord{Kind: "mkdir"}); !errors.Is(err, ErrOperationInProgress) {
		t.Fatalf("Begin while started err = %v, want ErrOperationInProgress", err)
	}

	if err := store.Complete(loaded, OperationResult{Status: "succeeded", Response: json.RawMessage(`{"ok":true}`)}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	replayed, err := store.Begin("op-1", fp, OperationRecord{Kind: "mkdir"})
	if err != nil {
		t.Fatalf("Begin after complete: %v", err)
	}
	if !replayed.Replayable() || replayed.Result == nil || replayed.Result.Status != "succeeded" {
		t.Fatalf("replayed record = %+v", replayed)
	}
	if got := string(replayed.Result.Response); got != `{"ok":true}` {
		t.Fatalf("replayed response = %s", got)
	}
}

func TestOperationStoreConflictsAndInvalidIDs(t *testing.T) {
	store, _ := newStoreForTest(t)
	fp := OperationFingerprint("mkdir", "loc", "/dir")
	beginTestOperation(t, store, "op-conflict", fp)
	if _, err := store.Begin("op-conflict", OperationFingerprint("mkdir", "loc", "/other"), OperationRecord{Kind: "mkdir"}); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("conflict err = %v, want ErrOperationConflict", err)
	}
	if _, err := store.Load("../escape"); err == nil {
		t.Fatal("Load accepted an invalid operation id")
	}
	if _, err := store.Load("missing"); err != nil {
		t.Fatalf("Load missing = %v, want nil", err)
	}
}

func TestOperationStoreUnknownAndAbsent(t *testing.T) {
	store, _ := newStoreForTest(t)
	fp := OperationFingerprint("remove", "loc", "/dir/file")
	rec := beginTestOperation(t, store, "op-unknown", fp)
	if err := store.MarkStarted(rec); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	if err := store.MarkUnknown(rec, "outcome_unknown", "remote call timed out"); err != nil {
		t.Fatalf("MarkUnknown: %v", err)
	}
	if _, err := store.Begin("op-unknown", fp, OperationRecord{Kind: "remove"}); !errors.Is(err, ErrOperationUnknown) {
		t.Fatalf("Begin unknown err = %v, want ErrOperationUnknown", err)
	}

	absent := beginTestOperation(t, store, "op-absent", OperationFingerprint("truncate", "loc", "/dir"))
	if err := store.MarkAbsent(absent); err != nil {
		t.Fatalf("MarkAbsent: %v", err)
	}
	reclaimed, err := store.Begin("op-absent", OperationFingerprint("truncate", "loc", "/dir"), OperationRecord{Kind: "truncate"})
	if err != nil {
		t.Fatalf("Begin after absent: %v", err)
	}
	if reclaimed.State != OperationStateIntent || reclaimed.AttemptStarted {
		t.Fatalf("reclaimed = %+v, want fresh intent", reclaimed)
	}
}

func TestOperationStoreRejectsCorruptAndUnsupportedRecords(t *testing.T) {
	store, _ := newStoreForTest(t)
	if err := os.WriteFile(filepath.Join(store.Dir(), "bad.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt record: %v", err)
	}
	if _, err := store.Load("bad"); err == nil {
		t.Fatal("Load accepted corrupt JSON")
	}
	unsupported, _ := json.Marshal(OperationRecord{Schema: 99, OperationID: "newer", State: OperationStateIntent})
	if err := os.WriteFile(filepath.Join(store.Dir(), "newer.json"), unsupported, 0o600); err != nil {
		t.Fatalf("write unsupported record: %v", err)
	}
	if _, err := store.Load("newer"); err == nil {
		t.Fatal("Load accepted an unsupported schema")
	}
}

func TestOperationStoreCleanupKeepsPendingRecords(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store, err := newOperationStore(dir, func() time.Time { return now })
	if err != nil {
		t.Fatalf("newOperationStore: %v", err)
	}
	fp := OperationFingerprint("mkdir", "loc", "/kept")
	beginTestOperation(t, store, "op-kept", fp)
	expired := OperationRecord{
		Schema:      operationRecordSchema,
		OperationID: "op-expired",
		Fingerprint: fp,
		Kind:        "mkdir",
		State:       OperationStateCompleted,
		CreatedAt:   now.Add(-8 * 24 * time.Hour),
		CompletedAt: now.Add(-8 * 24 * time.Hour),
		Result:      &OperationResult{Status: "succeeded"},
	}
	expiredJSON, _ := json.Marshal(expired)
	if err := os.WriteFile(filepath.Join(dir, "op-expired.json"), expiredJSON, 0o600); err != nil {
		t.Fatalf("write expired record: %v", err)
	}

	reopened, err := newOperationStore(dir, func() time.Time { return now })
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if _, err := reopened.Load("op-expired"); err != nil {
		t.Fatalf("Load expired: %v", err)
	}
	if rec, _ := reopened.Load("op-expired"); rec != nil {
		t.Fatal("expired completed record was not removed")
	}
	if rec, err := reopened.Load("op-kept"); err != nil || rec == nil {
		t.Fatalf("pending record removed: rec=%v err=%v", rec, err)
	}

	pending, err := reopened.Pending()
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending) != 1 || pending[0].OperationID != "op-kept" {
		t.Fatalf("Pending = %+v, want only op-kept", pending)
	}
}

func TestOperationStoreLeavesNoTempFiles(t *testing.T) {
	store, _ := newStoreForTest(t)
	beginTestOperation(t, store, "op-temp", OperationFingerprint("mkdir", "loc", "/d"))
	entries, err := os.ReadDir(store.Dir())
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != "op-temp.json" {
			t.Fatalf("unexpected entry %q in operation store", entry.Name())
		}
	}
}
