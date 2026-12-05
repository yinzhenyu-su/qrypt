package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/control"
	"github.com/yinzhenyu/qrypt/pkg/drive"
	syncpkg "github.com/yinzhenyu/qrypt/pkg/syncer"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
)

const operationKindSync = "sync"

// syncProgressInterval throttles handle writes while a sync run reports one
// sample per plan entry.
const syncProgressInterval = 250 * time.Millisecond

// SupportsSyncOperation reports that Core executes sync as a long operation.
func (s *coreOperationHandleService) SupportsSyncOperation() bool { return true }

// SyncDryRun runs the plan synchronously and returns its JSON result without
// creating a handle or mutating either side.
func (s *coreOperationHandleService) SyncDryRun(ctx context.Context, req control.LongOperationRequest) (json.RawMessage, error) {
	source, destination, err := syncTargets(req)
	if err != nil {
		return nil, err
	}
	runReq := s.syncRequest(source, destination, req)
	runReq.DryRun = true
	runReq.Resume = false
	result, err := syncpkg.Run(ctx, syncVFS{fs: s.core.fs}, s.waitSyncIdle, runReq)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("core: encode sync plan: %w", err)
	}
	return data, nil
}

func syncTargets(req control.LongOperationRequest) (syncpkg.Target, syncpkg.Target, error) {
	source, err := parseSyncTarget(req.Path)
	if err != nil {
		return syncpkg.Target{}, syncpkg.Target{}, err
	}
	destination, err := parseSyncTarget(req.Destination)
	if err != nil {
		return syncpkg.Target{}, syncpkg.Target{}, err
	}
	return source, destination, nil
}

// parseSyncTarget maps a virtual path (/MOUNT/...) to a VFS target. Local
// paths are rejected: Core cannot vouch for a client-side working directory.
func parseSyncTarget(raw string) (syncpkg.Target, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "/") {
		return syncpkg.Target{}, control.ErrSyncRequiresVirtualPaths
	}
	rest := strings.TrimPrefix(trimmed, "/")
	if rest == "" {
		return syncpkg.Target{}, control.ErrSyncRequiresVirtualPaths
	}
	mount, _, _ := strings.Cut(rest, "/")
	if mount == "" {
		return syncpkg.Target{}, control.ErrSyncRequiresVirtualPaths
	}
	vfsPath := "/" + path.Clean(rest)
	return syncpkg.Target{Kind: syncpkg.TargetVFS, Raw: trimmed, VFSPath: vfsPath, MountName: mount}, nil
}

func (s *coreOperationHandleService) syncRequest(source, destination syncpkg.Target, req control.LongOperationRequest) syncpkg.Request {
	conflict := strings.TrimSpace(req.Sync.Conflict)
	if conflict == "" {
		conflict = "error"
	}
	compare := strings.TrimSpace(req.Sync.Compare)
	if compare == "" {
		compare = "size-mtime"
	}
	return syncpkg.Request{
		Source:      source,
		Destination: destination,
		WorkDir:     s.core.runtimeLayout.RootDir,
		Delete:      req.Sync.Delete,
		Hash:        req.Sync.Hash,
		CompareMode: compare,
		Conflict:    conflict,
		Resume:      req.Sync.Resume,
	}
}

func (s *coreOperationHandleService) waitSyncIdle(ctx context.Context, _ any) error {
	if waiter, ok := s.core.fs.(interface{ WaitUploadsIdle(context.Context) error }); ok {
		return waiter.WaitUploadsIdle(ctx)
	}
	return nil
}

func (s *coreOperationHandleService) startSyncOperation(store *control.OperationHandleStore, handle *control.OperationHandle, req control.LongOperationRequest) error {
	source, destination, err := syncTargets(req)
	if err != nil {
		return err
	}
	handle.Kind = operationKindSync
	handle.SessionKey = syncpkg.SessionKey(source, destination)
	handle.State = control.OperationHandleRunning
	handle.TaskIDs = nil
	handle.Progress = control.OperationProgress{}
	started := time.Now().UTC()
	handle.StartedAt = &started
	if err := store.Update(handle); err != nil {
		return err
	}
	go s.runSyncOperation(s.ctx, store, handle.OperationID, req)
	return nil
}

func (s *coreOperationHandleService) runSyncOperation(ctx context.Context, store *control.OperationHandleStore, id string, req control.LongOperationRequest) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.setSyncCancel(id, cancel)
	defer s.clearSyncCancel(id)

	source, destination, err := syncTargets(req)
	if err != nil {
		s.finishSyncOperation(store, id, control.OperationHandleFailed, "sync_invalid_target", err.Error(), nil)
		return
	}
	runReq := s.syncRequest(source, destination, req)
	var progressMu sync.Mutex
	var lastWrite time.Time
	runReq.OnProgress = func(p syncpkg.Progress) {
		progressMu.Lock()
		defer progressMu.Unlock()
		if !lastWrite.IsZero() && time.Since(lastWrite) < syncProgressInterval {
			return
		}
		lastWrite = time.Now()
		s.updateSyncProgress(store, id, p)
	}
	result, err := syncpkg.Run(runCtx, syncVFS{fs: s.core.fs}, s.waitSyncIdle, runReq)
	if runCtx.Err() != nil {
		s.finishSyncOperation(store, id, control.OperationHandleCanceled, "", "", nil)
		return
	}
	if err != nil {
		code := "sync_failed"
		if errors.Is(err, syncpkg.ErrNoSession) {
			code = "sync_no_session"
		}
		s.finishSyncOperation(store, id, control.OperationHandleFailed, code, err.Error(), nil)
		return
	}
	data, err := json.Marshal(result)
	if err != nil {
		s.finishSyncOperation(store, id, control.OperationHandleFailed, "sync_encode_failed", err.Error(), nil)
		return
	}
	state := control.OperationHandleSucceeded
	if result.Summary.Failed > 0 {
		state = control.OperationHandlePartialFail
	}
	s.finishSyncOperation(store, id, state, "", "", data)
}

func (s *coreOperationHandleService) updateSyncProgress(store *control.OperationHandleStore, id string, p syncpkg.Progress) {
	handle, err := store.Load(id)
	if err != nil || handle == nil {
		return
	}
	if handle.State.Terminal() || handle.State == control.OperationHandleInterrupted {
		return
	}
	handle.Progress = control.OperationProgress{
		ItemsTotal:  p.ItemsTotal,
		ItemsDone:   p.ItemsDone,
		ItemsFailed: p.ItemsFailed,
		CurrentPath: p.CurrentPath,
		Phase:       p.Phase,
	}
	_ = store.Update(handle)
}

func (s *coreOperationHandleService) finishSyncOperation(store *control.OperationHandleStore, id string, state control.OperationHandleState, code, message string, data json.RawMessage) {
	handle, err := store.Load(id)
	if err != nil || handle == nil {
		return
	}
	if handle.State.Terminal() || handle.State == control.OperationHandleInterrupted {
		return
	}
	handle.State = state
	if code != "" {
		handle.Error = &control.OperationHandleError{Code: code, Message: message}
	}
	result := &control.OperationHandleResult{Status: string(state), Code: code, Message: message, Data: data}
	if state == control.OperationHandleCanceled {
		result.Status = "canceled"
	}
	handle.Result = result
	handle.Progress.Phase = ""
	_ = store.Update(handle)
}

func (s *coreOperationHandleService) recoverSyncHandle(store *control.OperationHandleStore, handle *control.OperationHandle) error {
	var req control.LongOperationRequest
	if len(handle.Request) > 0 {
		_ = json.Unmarshal(handle.Request, &req)
	}
	source, destination, err := syncTargets(req)
	if err != nil {
		markHandleInterrupted(handle, "operation_interrupted", "the sync request cannot be replayed")
		return store.Update(handle)
	}
	if !syncpkg.HasSession(s.core.runtimeLayout.RootDir, source, destination) {
		markHandleInterrupted(handle, "details_expired", "the sync session no longer exists for this operation")
		return store.Update(handle)
	}
	handle.State = control.OperationHandleRunning
	if handle.StartedAt == nil {
		started := time.Now().UTC()
		handle.StartedAt = &started
	}
	if err := store.Update(handle); err != nil {
		return err
	}
	req.Sync.Resume = true
	go s.runSyncOperation(s.ctx, store, handle.OperationID, req)
	return nil
}

func (s *coreOperationHandleService) setSyncCancel(id string, cancel context.CancelFunc) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if s.syncCancels == nil {
		s.syncCancels = map[string]context.CancelFunc{}
	}
	s.syncCancels[id] = cancel
}

func (s *coreOperationHandleService) clearSyncCancel(id string) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	delete(s.syncCancels, id)
}

func (s *coreOperationHandleService) cancelSyncOperation(id string) {
	s.syncMu.Lock()
	cancel := s.syncCancels[id]
	s.syncMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

var _ control.SyncDryRunner = (*coreOperationHandleService)(nil)
var _ control.SyncOperationSupporter = (*coreOperationHandleService)(nil)

// syncVFS exposes only the streaming capabilities the local executor relies
// on. Hiding the diagnostics/driver-copy surface forces the sync engine to
// stream through the VFS instead of asking a driver to copy server-side; the
// latter bypasses the VFS and is not valid for an in-Core run that must keep
// upload sessions and caches in sync.
type syncVFS struct {
	fs vfs.FileSystem
}

func (s syncVFS) Stat(ctx context.Context, path string) (drive.Entry, error) {
	return s.fs.Stat(ctx, path)
}

func (s syncVFS) List(ctx context.Context, path string) ([]drive.Entry, error) {
	return s.fs.List(ctx, path)
}

func (s syncVFS) Read(ctx context.Context, path string, offset, size int64) (io.ReadCloser, error) {
	return s.fs.Read(ctx, path, offset, size)
}

func (s syncVFS) Create(ctx context.Context, path string) error {
	return s.fs.Create(ctx, path)
}

func (s syncVFS) WriteAt(ctx context.Context, path string, data []byte, off int64) (int, error) {
	return s.fs.WriteAt(ctx, path, data, off)
}

func (s syncVFS) Flush(ctx context.Context, path string) error {
	return s.fs.Flush(ctx, path)
}

func (s syncVFS) Mkdir(ctx context.Context, path string) (drive.Entry, error) {
	return s.fs.Mkdir(ctx, path)
}

func (s syncVFS) Remove(ctx context.Context, path string) error {
	return s.fs.Remove(ctx, path)
}

func (s syncVFS) RemoveDir(ctx context.Context, path string) error {
	return s.fs.RemoveDir(ctx, path)
}

func (s syncVFS) Rename(ctx context.Context, oldPath, newPath string) error {
	return s.fs.Rename(ctx, oldPath, newPath)
}

func (s syncVFS) Truncate(ctx context.Context, path string, size int64) error {
	return s.fs.Truncate(ctx, path, size)
}

func (s syncVFS) Upload(ctx context.Context, path string, offset int64, r io.Reader) (int64, error) {
	uploader, ok := s.fs.(vfs.UploadWriter)
	if !ok {
		return offset, errors.New("core: filesystem does not support upload sessions")
	}
	return uploader.Upload(ctx, path, offset, r)
}

func (s syncVFS) SetModTime(ctx context.Context, path string, modTime time.Time) error {
	writer, ok := s.fs.(vfs.ModTimeWriter)
	if !ok {
		return nil
	}
	return writer.SetModTime(ctx, path, modTime)
}

func (s syncVFS) WaitUploadsIdle(ctx context.Context) error {
	if waiter, ok := s.fs.(interface{ WaitUploadsIdle(context.Context) error }); ok {
		return waiter.WaitUploadsIdle(ctx)
	}
	return nil
}
