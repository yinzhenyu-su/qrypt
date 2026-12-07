package mutation

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

// renameFixture provides stub Resolver/PendingRenamer/RenameView/Renamer.
type renameFixture struct {
	resolveEntry drive.Entry
	resolveErr   error
	parentEntry  drive.Entry
	parentName   string
	parentErr    error

	remoteEntry    drive.Entry
	remoteEntryOK  bool
	remoteEntryErr error

	pending            bool
	pendingSource      string
	pendingDestination bool
	pendingErr         error
	pendingCalls       int
	pendingArgs        [][3]string

	invalidated    int
	commits        [][2]string
	committedEntry drive.Entry

	renamerErr   error
	renamerEntry drive.Entry
	renameArgs   [][2]string

	// order records each coordinator call for precedence assertions.
	order       []string
	rebaseCalls int
}

func (f *renameFixture) Resolve(_ context.Context, _ string) (drive.Entry, error) {
	f.order = append(f.order, "resolve")
	return f.resolveEntry, f.resolveErr
}

func (f *renameFixture) Parent(_ context.Context, _ string) (drive.Entry, string, error) {
	f.order = append(f.order, "parent")
	return f.parentEntry, f.parentName, f.parentErr
}

func (f *renameFixture) RemoteEntry(_ context.Context, _ string) (drive.Entry, bool, error) {
	f.order = append(f.order, "remote_entry")
	return f.remoteEntry, f.remoteEntryOK, f.remoteEntryErr
}

func (f *renameFixture) IsPending(path string) bool {
	f.order = append(f.order, "is_pending")
	if !f.pending {
		return false
	}
	if f.pendingSource == "" {
		f.pendingSource = path
	}
	return path == f.pendingSource || f.pendingDestination
}

func (f *renameFixture) RenamePending(_ context.Context, oldPath, newPath, parentID, name string) error {
	f.pendingCalls++
	f.pendingArgs = append(f.pendingArgs, [3]string{newPath, parentID, name})
	f.order = append(f.order, "rename_pending")
	return f.pendingErr
}

func (f *renameFixture) RebasePendingUnder(_ context.Context, _, _ string, _ drive.Entry) error {
	f.rebaseCalls++
	f.order = append(f.order, "rebase_pending")
	return nil
}

func (f *renameFixture) InvalidateReadCache(drive.Entry) {
	f.invalidated++
	f.order = append(f.order, "invalidate")
}

func (f *renameFixture) CommitRemoteRename(oldPath, newPath string, entry drive.Entry) {
	f.commits = append(f.commits, [2]string{oldPath, newPath})
	f.committedEntry = entry
	f.order = append(f.order, "commit")
}

func (f *renameFixture) RenameMove(_ context.Context, entry drive.Entry, parentID, name string) (drive.Entry, error) {
	f.order = append(f.order, "renamemove")
	f.renameArgs = append(f.renameArgs, [2]string{parentID, name})
	if f.renamerErr != nil {
		// Mirror the real RemoteRenamer: on a PartialError the entry is
		// returned in its intermediate state (new name, old parent).
		entry.Name = f.renamerEntry.Name
		return entry, f.renamerErr
	}
	entry.Name = f.renamerEntry.Name
	entry.ParentID = f.renamerEntry.ParentID
	return entry, nil
}

func newRenameFixture() *renameFixture {
	return &renameFixture{
		resolveEntry: drive.Entry{ID: "id-a", ParentID: "parent-a", Name: "a.txt", Size: 7},
		parentEntry:  drive.Entry{ID: "parent-b"},
		parentName:   "b.txt",
		renamerEntry: drive.Entry{ID: "id-a", ParentID: "parent-b", Name: "b.txt", Size: 7},
	}
}

func (f *renameFixture) coordinator() *Coordinator {
	return NewCoordinator(f, f, f, f)
}

// TestCoordinatorRenameCommitsExactlyOnce: a successful remote rename
// resolves source, invalidates the read cache, and commits exactly once
// with normalized paths.
func TestCoordinatorRenameCommitsExactlyOnce(t *testing.T) {
	fx := newRenameFixture()
	if err := fx.coordinator().Rename(context.Background(), "/a.txt//", "/b.txt"); err != nil {
		t.Fatal(err)
	}
	if len(fx.commits) != 1 {
		t.Fatalf("commits = %+v, want exactly 1", fx.commits)
	}
	if fx.commits[0][0] != "/a.txt" || fx.commits[0][1] != "/b.txt" {
		t.Fatalf("commit paths = %+v, want normalized /a.txt -> /b.txt", fx.commits[0])
	}
	if fx.invalidated != 1 {
		t.Fatalf("read-cache invalidations = %d, want 1", fx.invalidated)
	}
	if len(fx.order) == 0 || fx.order[0] != "is_pending" {
		t.Fatalf("first call = %v, want pending probe first", fx.order)
	}
	if fx.pendingCalls != 0 {
		t.Fatalf("pending renames = %d, want 0 (probe only)", fx.pendingCalls)
	}
}

// TestCoordinatorRenameZeroCommitOnFailure: a plain rename failure commits
// nothing.
func TestCoordinatorRenameZeroCommitOnFailure(t *testing.T) {
	fx := newRenameFixture()
	fx.renamerErr = errors.New("remote boom")
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err == nil {
		t.Fatal("want remote error")
	}
	if len(fx.commits) != 0 {
		t.Fatalf("commits = %+v, want 0", fx.commits)
	}
}

// TestCoordinatorRenamePartialCommitsIntermediate: a PartialError commits
// the intermediate state (old parent + new name) exactly once.
func TestCoordinatorRenamePartialCommitsIntermediate(t *testing.T) {
	fx := newRenameFixture()
	fx.renamerErr = &PartialError{MoveErr: errors.New("move"), RollbackErr: errors.New("rollback")}
	fx.renamerEntry = drive.Entry{ID: "id-a", ParentID: "parent-a", Name: "b.txt", Size: 7}
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err == nil {
		t.Fatal("want partial error")
	}
	if len(fx.commits) != 1 {
		t.Fatalf("commits = %+v, want 1 (intermediate)", fx.commits)
	}
	if fx.commits[0][0] != "/a.txt" || fx.commits[0][1] != "/b.txt" {
		t.Fatalf("intermediate commit = %+v, want /a.txt -> /b.txt", fx.commits[0])
	}
	// The committed entry keeps the new name and old parent.
	if fx.committedEntry.Name != "b.txt" || fx.committedEntry.ParentID != "parent-a" {
		t.Fatalf("committed entry = %+v, want new name + old parent", fx.committedEntry)
	}
}

// TestCoordinatorRenamePendingDispatch: a pending-only rename goes through
// RenamePending and never touches the renamer or view commit.
func TestCoordinatorRenamePendingDispatch(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	if err := fx.coordinator().Rename(context.Background(), "/draft.txt", "/draft2.txt"); err != nil {
		t.Fatal(err)
	}
	if len(fx.commits) != 0 {
		t.Fatalf("commits = %+v, want 0 for pending rename", fx.commits)
	}
	if fx.pendingCalls != 1 {
		t.Fatalf("pending calls = %d, want 1", fx.pendingCalls)
	}
}

func TestCoordinatorRenamePendingRejectsOccupiedDestinationBeforeRemoteMove(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	fx.pendingDestination = true
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("rename error = %v, want existing pending destination", err)
	}
	if fx.pendingCalls != 0 || fx.invalidated != 0 || len(fx.commits) != 0 {
		t.Fatalf("rename had side effects: pending=%d invalidated=%d commits=%v", fx.pendingCalls, fx.invalidated, fx.commits)
	}
	for _, step := range fx.order {
		if step == "renamemove" {
			t.Fatal("remote moved before pending destination check")
		}
	}
}

// TestCoordinatorRenameRebasesDirectoryChildren: a renamed directory carries
// its pending descendants onto the renamed subtree; a renamed file has no
// descendants and must not trigger the rebase.
func TestCoordinatorRenameRebasesDirectoryChildren(t *testing.T) {
	dirFx := newRenameFixture()
	dirFx.resolveEntry = drive.Entry{ID: "id-dir", ParentID: "parent-a", Name: "dir", IsDir: true}
	dirFx.renamerEntry = drive.Entry{ID: "id-dir", ParentID: "parent-b", Name: "moved", IsDir: true}
	if err := dirFx.coordinator().Rename(context.Background(), "/dir", "/moved"); err != nil {
		t.Fatal(err)
	}
	if dirFx.rebaseCalls != 1 {
		t.Fatalf("rebase calls = %d, want 1 for a directory rename", dirFx.rebaseCalls)
	}
	if len(dirFx.order) < 2 || dirFx.order[len(dirFx.order)-1] != "rebase_pending" {
		t.Fatalf("call order = %v, want the rebase after the view commit", dirFx.order)
	}

	fileFx := newRenameFixture()
	if err := fileFx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err != nil {
		t.Fatal(err)
	}
	if fileFx.rebaseCalls != 0 {
		t.Fatalf("rebase calls = %d, want 0 for a file rename", fileFx.rebaseCalls)
	}
}

// TestCoordinatorRenameRejectsRoot: renaming to/from root fails.
func TestCoordinatorRenameRejectsRoot(t *testing.T) {
	fx := newRenameFixture()
	if err := fx.coordinator().Rename(context.Background(), "/", "/x"); err == nil {
		t.Fatal("want root rejection")
	}
	if err := fx.coordinator().Rename(context.Background(), "/x", "/"); err == nil {
		t.Fatal("want root rejection")
	}
	if len(fx.commits) != 0 {
		t.Fatalf("commits = %+v, want 0", fx.commits)
	}
}

// TestCoordinatorRenameSourceMissingSkipsDestination: when the source does
// not exist, the destination parent is never resolved (no useless remote
// request, error precedence preserved).
func TestCoordinatorRenameSourceMissingSkipsDestination(t *testing.T) {
	fx := newRenameFixture()
	fx.resolveErr = errors.New("source not found")
	if err := fx.coordinator().Rename(context.Background(), "/missing.txt", "/b.txt"); err == nil {
		t.Fatal("want source error")
	}
	parents := 0
	for _, step := range fx.order {
		if step == "parent" {
			parents++
		}
	}
	if parents != 0 {
		t.Fatalf("parent calls = %d, want 0 (source missing)", parents)
	}
	if fx.invalidated != 0 || len(fx.commits) != 0 {
		t.Fatalf("side effects on missing source: invalidated=%d commits=%d", fx.invalidated, len(fx.commits))
	}
}

// TestCoordinatorRenameDestinationFailureNoSideEffects: when the source
// resolves but the destination parent fails, the renamer is not called,
// nothing commits, and the read cache is not invalidated.
func TestCoordinatorRenameDestinationFailureNoSideEffects(t *testing.T) {
	fx := newRenameFixture()
	fx.parentErr = errors.New("dest parent not found")
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/missing-dir/b.txt"); err == nil {
		t.Fatal("want destination error")
	}
	for _, step := range fx.order {
		switch step {
		case "renamemove", "invalidate", "commit":
			t.Fatalf("unexpected %q on destination failure", step)
		}
	}
	if len(fx.commits) != 0 || fx.invalidated != 0 {
		t.Fatalf("side effects on destination failure: invalidated=%d commits=%d", fx.invalidated, len(fx.commits))
	}
}

// TestCoordinatorRenamePendingWithRemoteMovesObject: a pending source that
// still has a backend object must move that object and re-point the pending
// record, instead of leaving the old name behind.
func TestCoordinatorRenamePendingWithRemoteMovesObject(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	fx.remoteEntry = drive.Entry{ID: "id-a", ParentID: "parent-a", Name: "a.txt", Size: 7}
	fx.remoteEntryOK = true
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err != nil {
		t.Fatal(err)
	}
	if len(fx.commits) != 1 || fx.commits[0] != [2]string{"/a.txt", "/b.txt"} {
		t.Fatalf("commits = %+v, want one /a.txt -> /b.txt", fx.commits)
	}
	if fx.invalidated != 1 {
		t.Fatalf("read-cache invalidations = %d, want 1", fx.invalidated)
	}
	if fx.pendingCalls != 1 {
		t.Fatalf("pending renames = %d, want 1", fx.pendingCalls)
	}
	if got := fx.pendingArgs[0]; got != [3]string{"/b.txt", "parent-b", "b.txt"} {
		t.Fatalf("pending rename args = %v, want [/b.txt parent-b b.txt]", got)
	}
}

// TestCoordinatorRenamePendingWithRemotePartial: a partial remote rename
// commits the intermediate state and moves the pending record to it while
// keeping its recorded parent.
func TestCoordinatorRenamePendingWithRemotePartial(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	fx.remoteEntry = drive.Entry{ID: "id-a", ParentID: "parent-a", Name: "a.txt", Size: 7}
	fx.remoteEntryOK = true
	fx.renamerErr = &PartialError{MoveErr: errors.New("move")}
	fx.renamerEntry = drive.Entry{ID: "id-a", ParentID: "parent-a", Name: "b.txt", Size: 7}
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err == nil {
		t.Fatal("want partial error")
	}
	if len(fx.commits) != 1 || fx.commits[0] != [2]string{"/a.txt", "/b.txt"} {
		t.Fatalf("commits = %+v, want one intermediate /a.txt -> /b.txt", fx.commits)
	}
	if got := fx.pendingArgs[0]; got != [3]string{"/b.txt", "", "b.txt"} {
		t.Fatalf("pending rename args = %v, want [/b.txt <keep-parent> b.txt]", got)
	}
}

// TestCoordinatorRenamePendingWithRemoteFailure: a failing remote move leaves
// the pending record untouched.
func TestCoordinatorRenamePendingWithRemoteFailure(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	fx.remoteEntry = drive.Entry{ID: "id-a", ParentID: "parent-a", Name: "a.txt", Size: 7}
	fx.remoteEntryOK = true
	fx.renamerErr = errors.New("remote boom")
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err == nil {
		t.Fatal("want remote error")
	}
	if len(fx.commits) != 0 {
		t.Fatalf("commits = %+v, want 0", fx.commits)
	}
	if fx.pendingCalls != 0 {
		t.Fatalf("pending renames = %d, want 0", fx.pendingCalls)
	}
}

// TestCoordinatorRenamePendingSkipsSourceResolve: a pending source is never
// resolved as a remote entry; the backend probe is a separate, narrower call
// that a pending-only path (no backend object) answers without a rename.
func TestCoordinatorRenamePendingSkipsSourceResolve(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	if err := fx.coordinator().Rename(context.Background(), "/draft.txt", "/draft2.txt"); err != nil {
		t.Fatal(err)
	}
	for _, step := range fx.order {
		if step == "resolve" {
			t.Fatal("source resolve called for a pending rename")
		}
	}
	if fx.pendingCalls != 1 {
		t.Fatalf("pending renames = %d, want 1", fx.pendingCalls)
	}
}

// TestCoordinatorRenamePendingDestinationFailureSkipsRename: a pending
// source with a failing destination parent does not execute the pending
// rename.
func TestCoordinatorRenamePendingDestinationFailureSkipsRename(t *testing.T) {
	fx := newRenameFixture()
	fx.pending = true
	fx.parentErr = errors.New("dest parent not found")
	if err := fx.coordinator().Rename(context.Background(), "/draft.txt", "/missing/draft2.txt"); err == nil {
		t.Fatal("want destination error")
	}
	if fx.pendingCalls != 0 {
		t.Fatalf("pending renames executed = %d, want 0", fx.pendingCalls)
	}
}

// TestCoordinatorRenameSuccessOrder: the success path runs in the order
// probe -> resolve source -> parent -> invalidate -> renamemove -> commit.
func TestCoordinatorRenameSuccessOrder(t *testing.T) {
	fx := newRenameFixture()
	if err := fx.coordinator().Rename(context.Background(), "/a.txt", "/b.txt"); err != nil {
		t.Fatal(err)
	}
	want := []string{"is_pending", "resolve", "parent", "invalidate", "renamemove", "commit"}
	if len(fx.order) != len(want) {
		t.Fatalf("order = %v, want %v", fx.order, want)
	}
	for i := range want {
		if fx.order[i] != want[i] {
			t.Fatalf("order[%d] = %q, want %q (full order %v)", i, fx.order[i], want[i], fx.order)
		}
	}
}

// TestCoordinatorRenameRollsBackProviderAdjustedName: when the backend stores
// the rename under a different name (a conflict suffix appended after the
// destination name appeared), the coordinator moves it back and reports a
// conflict instead of committing a view path whose name does not match.
func TestCoordinatorRenameRollsBackProviderAdjustedName(t *testing.T) {
	f := newRenameFixture()
	f.renamerEntry = drive.Entry{ID: "id-a", ParentID: "parent-b", Name: "b.txt (1)", Size: 7}
	err := f.coordinator().Rename(context.Background(), "/a.txt", "/b.txt")
	if !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("Rename error = %v, want drive.ErrConflict", err)
	}
	if len(f.commits) != 0 {
		t.Fatalf("commits = %v, want none after a mismatched rename", f.commits)
	}
	if len(f.renameArgs) != 2 {
		t.Fatalf("RenameMove calls = %d, want the forward and rollback renames", len(f.renameArgs))
	}
	if f.renameArgs[1][0] != "parent-a" || f.renameArgs[1][1] != "a.txt" {
		t.Fatalf("rollback rename = %v, want parent-a/a.txt", f.renameArgs[1])
	}
}
