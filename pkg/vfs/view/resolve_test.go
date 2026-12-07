package view

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/vfs/vfstypes"
)

type fakeResolver struct {
	cached      map[string]drive.Entry
	unavailable map[string]bool
	recentLocal map[string]bool
	committed   []drive.Entry
}

func (r *fakeResolver) CachedEntry(path string) (drive.Entry, bool) {
	entry, ok := r.cached[vfstypes.CleanVirtualPath(path)]
	return entry, ok
}

func (r *fakeResolver) CommitResolvedChildren(_ string, name string, entries []drive.Entry) (drive.Entry, bool) {
	r.committed = CloneEntries(entries)
	for _, entry := range entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return drive.Entry{}, false
}

func (r *fakeResolver) IsUnavailable(path string) bool {
	return r.unavailable[vfstypes.CleanVirtualPath(path)]
}

func (r *fakeResolver) IsRecentLocalDir(path string) bool {
	return r.recentLocal[vfstypes.CleanVirtualPath(path)]
}

func TestResolveWithRuntimeReturnsCachedEntry(t *testing.T) {
	runtime := &fakeResolver{
		cached: map[string]drive.Entry{"/file.txt": {ID: "file", Name: "file.txt"}},
	}
	entry, err := ResolveWithRuntime(context.Background(), "/file.txt", runtime, func(context.Context, string) (drive.Entry, error) {
		t.Fatal("parent resolver should not be called")
		return drive.Entry{}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ID != "file" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestResolveWithRuntimeListsParentAndCommitsChildren(t *testing.T) {
	runtime := &fakeResolver{}
	entry, err := ResolveWithRuntime(context.Background(), "/dir/file.txt", runtime,
		func(context.Context, string) (drive.Entry, error) {
			return drive.Entry{ID: "dir", Name: "dir", IsDir: true}, nil
		},
		func(_ context.Context, parentPath, parentID string) ([]drive.Entry, error) {
			if parentPath != "/dir" || parentID != "dir" {
				t.Fatalf("list parentPath=%q parentID=%q", parentPath, parentID)
			}
			return []drive.Entry{{ID: "file", Name: "file.txt"}}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ID != "file" || len(runtime.committed) != 1 {
		t.Fatalf("entry=%+v committed=%+v", entry, runtime.committed)
	}
}

func TestResolveWithRuntimeSkipsRecentLocalDir(t *testing.T) {
	runtime := &fakeResolver{recentLocal: map[string]bool{"/dir": true}}
	_, err := ResolveWithRuntime(context.Background(), "/dir/file.txt", runtime,
		func(context.Context, string) (drive.Entry, error) {
			return drive.Entry{ID: "dir", Name: "dir", IsDir: true}, nil
		},
		func(context.Context, string, string) ([]drive.Entry, error) {
			t.Fatal("list children should not be called")
			return nil, nil
		},
	)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestResolveWithRuntimeRefusesUnavailable(t *testing.T) {
	runtime := &fakeResolver{unavailable: map[string]bool{"/gone.txt": true}}
	_, err := ResolveWithRuntime(context.Background(), "/gone.txt", runtime,
		func(context.Context, string) (drive.Entry, error) { return drive.Entry{}, nil },
		func(context.Context, string, string) ([]drive.Entry, error) { return nil, nil },
	)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestCommitResolvedChildrenKeepsFirstDuplicateName pins the defense against a
// listing that reports two entries under the same name (for example two
// ciphertexts that decrypt to one plaintext name): the view must stay
// deterministic instead of letting map insertion order pick the winner.
func TestCommitResolvedChildrenKeepsFirstDuplicateName(t *testing.T) {
	overlay, _ := NewOverlayDelayedDeleteState()
	view := NewView("root", time.Now(), overlay)
	resolve := NewResolve(view, overlay)
	entries := []drive.Entry{
		{ID: "first", ParentID: "parent", Name: "dup.txt", Size: 1},
		{ID: "second", ParentID: "parent", Name: "dup.txt", Size: 2},
	}
	found, ok := resolve.CommitResolvedChildren("/dir", "dup.txt", entries)
	if !ok || found.ID != "first" {
		t.Fatalf("resolved = %+v ok=%v, want the first duplicate", found, ok)
	}
	cached, ok := view.CachedEntry("/dir/dup.txt")
	if !ok || cached.ID != "first" {
		t.Fatalf("cached = %+v ok=%v, want the first duplicate", cached, ok)
	}
}
