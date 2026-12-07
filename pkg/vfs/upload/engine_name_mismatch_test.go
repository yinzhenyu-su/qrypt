package upload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// TestExecuteRejectsUploadStoredUnderProviderAdjustedName pins that an upload
// whose object the provider stored under a different name (for example Quark
// appends " (1)" when the target appears after our pre-flight listing) is not
// published: the object is rolled back, the failure is classified as a
// conflict (retryable, so the next attempt re-prepares and replaces the name),
// and the pending record keeps the diagnostic.
func TestExecuteRejectsUploadStoredUnderProviderAdjustedName(t *testing.T) {
	store, err := NewPendingStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(store.StagingDir(), "up.staging")
	if err := os.WriteFile(staging, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	pending := PendingUpload{
		Path:      "/up.txt",
		FID:       "fid-up",
		ParentID:  "parent",
		Name:      "up.txt",
		LocalPath: staging,
		Size:      4,
		Frozen:    true,
	}
	if err := store.SaveUpload(pending); err != nil {
		t.Fatal(err)
	}
	current, ok := store.UploadByPath(pending.Path)
	if !ok {
		t.Fatal("pending upload disappeared")
	}

	remote := &targetIndexRemote{putNameOverride: "up.txt (1)"}
	runtime := &retryRecordingRuntime{}
	engine := NewEngine(EngineDeps{
		Remote:        remote,
		Observer:      &fakeCommitObserver{},
		Pending:       NewStoreAdapter(store),
		Runtime:       runtime,
		View:          &recordingView{},
		Invalidations: &recordingInvalidations{store: store},
		Snapshot:      &fakeCommitSnapshot{},
		Faults:        &fakeCommitFaults{},
	})

	err = engine.Execute(context.Background(), current)
	if err == nil {
		t.Fatal("Execute published an upload stored under a provider-adjusted name")
	}
	if !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("Execute error = %v, want drive.ErrConflict", err)
	}
	if !strings.Contains(err.Error(), "up.txt (1)") {
		t.Fatalf("Execute error = %v, want the stored name in the diagnostic", err)
	}
	if len(remote.removed) != 1 || remote.removed[0] != "uploaded-up.txt" {
		t.Fatalf("removed = %v, want the renamed object rolled back", remote.removed)
	}
	if len(runtime.requeued) != 1 {
		t.Fatalf("requeued = %d, want the retry scheduled", len(runtime.requeued))
	}
	record, ok := store.UploadByPath(pending.Path)
	if !ok {
		t.Fatal("pending record disappeared after the conflict")
	}
	if record.PermanentFail || record.LastError == "" || record.NextAttemptAt == 0 {
		t.Fatalf("failure state = %+v, want retryable failure with next attempt", record)
	}
}
