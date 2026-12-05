package core

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/control"
	"github.com/yinzhenyu/qrypt/pkg/drivers/localfs"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

// TestDirectCopyIsVisibleThroughVFS pins the contract behind direct driver
// copies: after coreFSService.Copy the owner filesystem must list, stat and read
// the copied entry immediately. A driver-level copy bypasses the VFS committer,
// so without cache invalidation the owner keeps serving the pre-copy listing
// until the TTL expires; that exact regression was found while moving sync into
// the Core.
func TestDirectCopyIsVisibleThroughVFS(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	remote := t.TempDir()
	fs, err := vfs.New(localfs.New(remote), vfs.Options{
		Name:          "loc",
		StorageDir:    filepath.Join(t.TempDir(), "cache"),
		UploadDelay:   10 * time.Millisecond,
		DeleteDelay:   10 * time.Millisecond,
		UploadWorkers: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stopTestVFS(t, fs)
	fs.Start(ctx)
	svc := coreFSService{core: newTestCore(t, fs)}

	if err := os.MkdirAll(filepath.Join(remote, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(remote, "dst"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "src", "a.txt"), []byte("direct-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, "dst", "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Populate the destination listing cache before the copy so the assertion
	// below proves invalidation instead of a cold read.
	if _, err := svc.List(ctx, "/dst"); err != nil {
		t.Fatalf("list before copy: %v", err)
	}

	if _, err := svc.Copy(ctx, control.FSCopyRequest{Source: "/src/a.txt", Destination: "/dst/a.txt"}); err != nil {
		t.Fatalf("direct copy: %v", err)
	}

	entry, err := svc.Stat(ctx, "/dst/a.txt")
	if err != nil {
		t.Fatalf("stat after copy: %v", err)
	}
	if entry.Size != int64(len("direct-copy")) {
		t.Fatalf("stat size = %d, want %d", entry.Size, len("direct-copy"))
	}
	list, err := svc.List(ctx, "/dst")
	if err != nil {
		t.Fatalf("list after copy: %v", err)
	}
	found := false
	for _, item := range list {
		if item.Name == "a.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("destination listing did not observe copied file: %+v", list)
	}
	stream, err := svc.ReadStream(ctx, "/dst/a.txt", 0, int64(len("direct-copy")), false)
	if err != nil {
		t.Fatalf("read after copy: %v", err)
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read copied content: %v", err)
	}
	if string(data) != "direct-copy" {
		t.Fatalf("read copied content = %q, want %q", data, "direct-copy")
	}
}
