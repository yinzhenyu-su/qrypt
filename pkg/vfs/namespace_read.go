package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/vfs/vfstypes"
)

func (n *Namespace) FlushReadCache() error {
	n.mu.RLock()
	defer n.mu.RUnlock()
	var errs []error
	for _, fs := range n.mounts {
		if err := fs.FlushReadCache(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (n *Namespace) ClearReadCache() error {
	n.mu.RLock()
	defer n.mu.RUnlock()
	var errs []error
	for _, fs := range n.mounts {
		if err := fs.ClearReadCache(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// InvalidateListCache routes a listing refresh through the owning mount.
func (n *Namespace) InvalidateListCache(ctx context.Context, path string) error {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return err
	}
	if root {
		// The namespace root is derived from configuration, not from a
		// backend listing, so there is nothing to invalidate.
		return nil
	}
	return mount.InvalidateListCache(ctx, rest)
}

// NotifyInvalidation publishes stale kernel-view paths for a namespace path so
// FUSE sessions subscribed to the namespace refresh it.
func (n *Namespace) NotifyInvalidation(ctx context.Context, path string) error {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return err
	}
	if root {
		return nil
	}
	return mount.NotifyInvalidation(ctx, rest)
}

func (n *Namespace) ClearReadCacheForMount(name string) error {
	name = vfstypes.CleanMountName(name)
	n.mu.RLock()
	mount, ok := n.mounts[name]
	n.mu.RUnlock()
	if !ok {
		return fmt.Errorf("vfs: unknown mount %q", name)
	}
	return mount.ClearReadCache()
}

func (n *Namespace) CloseReadCache() error {
	n.mu.RLock()
	defer n.mu.RUnlock()
	var errs []error
	for _, fs := range n.mounts {
		if err := fs.CloseReadCache(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (n *Namespace) StartDirectoryPrefetch(ctx context.Context) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, fs := range n.mounts {
		fs.StartDirectoryPrefetch(ctx)
	}
}

func (n *Namespace) Stat(ctx context.Context, path string) (drive.Entry, error) {
	if isVirtualRootAppleMetadataPath(path) {
		return virtualRootAppleMetadataEntry(path), nil
	}
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return drive.Entry{}, err
	}
	if root {
		return drive.Entry{ID: "/", Name: "/", IsDir: true, ModTime: n.createdAt, CreatedAt: n.createdAt, UpdatedAt: n.createdAt}, nil
	}
	if rest == "/" {
		name := strings.Trim(strings.TrimPrefix(vfstypes.CleanVirtualPath(path), "/"), "/")
		return drive.Entry{ID: "/" + name, ParentID: "/", Name: name, IsDir: true, ModTime: n.createdAt, CreatedAt: n.createdAt, UpdatedAt: n.createdAt}, nil
	}
	return mount.Stat(ctx, rest)
}

func (n *Namespace) List(ctx context.Context, path string) ([]drive.Entry, error) {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if root {
		return n.rootEntries(), nil
	}
	return mount.List(ctx, rest)
}

func (n *Namespace) ListPage(ctx context.Context, path, cursor string, limit int) (ListPageResult, error) {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return ListPageResult{}, err
	}
	if root {
		return paginateEntries(n.rootEntries(), cursor, limit), nil
	}
	return mount.ListPage(ctx, rest, cursor, limit)
}

func (n *Namespace) RemoteList(ctx context.Context, path string) ([]drive.Entry, error) {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if root {
		return n.rootEntries(), nil
	}
	return mount.RemoteList(ctx, rest)
}

func (n *Namespace) Read(ctx context.Context, path string, offset, size int64) (io.ReadCloser, error) {
	if isVirtualRootAppleMetadataPath(path) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if root {
		return nil, fmt.Errorf("vfs: cannot read namespace root")
	}
	return mount.Read(ctx, rest, offset, size)
}

// ReadStream opens a bounded-memory sequential reader for a mounted path.
func (n *Namespace) ReadStream(ctx context.Context, path string) (io.ReadCloser, error) {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if root {
		return nil, fmt.Errorf("vfs: cannot stream namespace root")
	}
	streamer, ok := any(mount).(StreamReader)
	if !ok {
		return nil, fmt.Errorf("vfs: sequential read stream unsupported")
	}
	return streamer.ReadStream(ctx, rest)
}

// ReadStreamAt opens a bounded-memory sequential reader starting at offset.
func (n *Namespace) ReadStreamAt(ctx context.Context, path string, offset int64) (io.ReadCloser, error) {
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if root {
		return nil, fmt.Errorf("vfs: cannot stream namespace root")
	}
	streamer, ok := any(mount).(StreamReaderAt)
	if !ok {
		return nil, fmt.Errorf("vfs: offset read stream unsupported")
	}
	return streamer.ReadStreamAt(ctx, rest, offset)
}

// ReleaseReadSession forwards open-file lifecycle cleanup to every mounted
// VFS. Session identifiers are process-wide, so at most one mount owns it.
func (n *Namespace) ReleaseReadSession(sessionID uint64) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, mount := range n.mounts {
		mount.ReleaseReadSession(sessionID)
	}
}

func (n *Namespace) CancelReadPrefetch(ctx context.Context, path string) error {
	if isVirtualRootAppleMetadataPath(path) {
		return nil
	}
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return err
	}
	if root {
		return nil
	}
	return mount.CancelReadPrefetch(ctx, rest)
}

func (n *Namespace) ReadRaw(ctx context.Context, path string, offset, size int64) (io.ReadCloser, error) {
	if isVirtualRootAppleMetadataPath(path) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	mount, rest, root, err := n.resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if root {
		return nil, fmt.Errorf("vfs: cannot read namespace root")
	}
	return mount.ReadRaw(ctx, rest, offset, size)
}

func (n *Namespace) RefreshPath(path string) {
	mount, rest, _, err := n.resolve(context.Background(), path)
	if err != nil || mount == nil {
		return
	}
	mount.RefreshPath(rest)
}
