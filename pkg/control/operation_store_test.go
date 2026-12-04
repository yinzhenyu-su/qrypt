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

func TestOperationStoreAbandon(t *testing.T) {
	store, now := newStoreForTest(t)
	rec := beginTestOperation(t, store, "op-abandon", "sha256:x")
	if err := store.MarkStarted(rec); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	if err := store.MarkUnknown(rec, "outcome_unknown", "timeout"); err != nil {
		t.Fatalf("MarkUnknown: %v", err)
	}
	if err := store.Abandon(rec, "", "operator confirmed the file exists manually"); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if rec.State != OperationStateAbandoned || rec.Error == nil || rec.Error.Code != "forgotten_by_operator" {
		t.Fatalf("abandoned record = state %q error %+v", rec.State, rec.Error)
	}
	loaded, err := store.Load("op-abandon")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded == nil || loaded.State != OperationStateAbandoned {
		t.Fatalf("reloaded record = %+v", loaded)
	}
	pending, err := store.Pending()
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("Pending after abandon = %d, want 0", len(pending))
	}

	// Absent and completed records must keep their retry/replay meaning.
	absent := beginTestOperation(t, store, "op-absent", "sha256:y")
	if err := store.MarkAbsent(absent); err != nil {
		t.Fatalf("MarkAbsent: %v", err)
	}
	if err := store.Abandon(absent, "", ""); err == nil {
		t.Fatal("Abandon(absent) succeeded, want error")
	}
	done := beginTestOperation(t, store, "op-done", "sha256:z")
	if err := store.Complete(done, OperationResult{Status: "succeeded"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := store.Abandon(done, "", ""); err == nil {
		t.Fatal("Abandon(completed) succeeded, want error")
	}

	// Abandoned records are terminal and exempt from retention cleanup.
	*now = now.Add(30 * 24 * time.Hour)
	reopened, err := newOperationStore(store.Dir(), func() time.Time { return *now })
	if err != nil {
		t.Fatalf("newOperationStore: %v", err)
	}
	kept, err := reopened.Load("op-abandon")
	if err != nil || kept == nil {
		t.Fatalf("abandoned record pruned: rec=%v err=%v", kept, err)
	}
}

func TestOperationStorePendingIncludesAttentionStates(t *testing.T) {
	store, _ := newStoreForTest(t)
	beginTestOperation(t, store, "op-intent", "sha256:a")
	started := beginTestOperation(t, store, "op-started", "sha256:b")
	if err := store.MarkStarted(started); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	unknown := beginTestOperation(t, store, "op-unknown", "sha256:c")
	if err := store.MarkStarted(unknown); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	if err := store.MarkUnknown(unknown, "outcome_unknown", "timeout"); err != nil {
		t.Fatalf("MarkUnknown: %v", err)
	}
	done := beginTestOperation(t, store, "op-done", "sha256:d")
	if err := store.Complete(done, OperationResult{Status: "succeeded"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	pending, err := store.Pending()
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	got := map[string]bool{}
	for _, rec := range pending {
		got[rec.OperationID] = true
		if !rec.NeedsAttention() {
			t.Fatalf("pending record %s does not need attention", rec.OperationID)
		}
	}
	for _, id := range []string{"op-intent", "op-started", "op-unknown"} {
		if !got[id] {
			t.Errorf("Pending() missing %s", id)
		}
	}
	if got["op-done"] {
		t.Error("Pending() includes completed record")
	}
}

func TestOperationStoreBeginRefusesAbandoned(t *testing.T) {
	store, _ := newStoreForTest(t)
	rec := beginTestOperation(t, store, "op-gone", "sha256:g")
	if err := store.MarkStarted(rec); err != nil {
		t.Fatalf("MarkStarted: %v", err)
	}
	if err := store.MarkUnknown(rec, "outcome_unknown", "timeout"); err != nil {
		t.Fatalf("MarkUnknown: %v", err)
	}
	if err := store.Abandon(rec, "", "operator gave up"); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if _, err := store.Begin("op-gone", "sha256:g", OperationRecord{Kind: "mkdir", Path: "/dir"}); !errors.Is(err, ErrOperationUnknown) {
		t.Fatalf("Begin(abandoned) error = %v, want ErrOperationUnknown", err)
	}
	if rec.State != OperationStateAbandoned {
		t.Fatalf("abandoned record state changed to %q", rec.State)
	}
}
