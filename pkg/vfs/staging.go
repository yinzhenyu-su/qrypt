package vfs

import (
	"context"
	"errors"
	"fmt"
	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/logging"
	"github.com/yinzhenyu/qrypt/pkg/util"
	"github.com/yinzhenyu/qrypt/pkg/vfs/upload"
	"github.com/yinzhenyu/qrypt/pkg/vfs/vfstypes"
	"github.com/yinzhenyu/qrypt/pkg/vfs/view"
	"io"
	"os"
	pathpkg "path"
	"time"
)

// --- staging_write.go ---

func (v *VFS) Create(ctx context.Context, path string) (err error) {
	v.subtreeMu.RLock()
	defer v.subtreeMu.RUnlock()
	defer func() { v.recordHealthResult(drive.HealthOpCreate, err) }()
	if err := newVFSDriverRuntime(v.driver, v.testEnabled).RequireCapability(drive.CapabilitySourceUploader, "upload"); err != nil {
		return err
	}
	path = vfstypes.CleanVirtualPath(path)
	unlock := v.lockPath(path)
	defer unlock()
	return v.createLocked(ctx, path)
}

func (v *VFS) createLocked(ctx context.Context, path string) error {
	return v.createLockedWithStore(ctx, path, v.uploads, newVFSUploadWriteHashTracker(v.uploads, v.driver))
}

func (v *VFS) createLockedWithStore(ctx context.Context, path string, store *upload.Domain, hashes vfsUploadWriteHashTracker) error {
	path = vfstypes.CleanVirtualPath(path)
	v.restoreDeletedAncestor(pathpkg.Dir(path))
	v.cancelDeletedFile(path)
	parent, name, err := v.parent(ctx, path)
	if err != nil {
		return err
	}
	v.unhideCopyChild(pathpkg.Dir(path), name)
	old, hadOld := store.PendingByPath(path)
	fid := upload.NewStagingFID(path)
	localPath, err := store.CreateStaging(fid)
	if err != nil {
		return err
	}
	now := util.Now()
	pending := PendingUpload{Path: path, FID: fid, ParentID: parent.ID, Name: name, LocalPath: localPath, ModTime: now.UnixNano()}
	if err := store.SavePending(pending); err != nil {
		_ = store.RemoveStaging(localPath)
		return err
	}
	hashes.Start(pending)
	if hadOld && !old.Frozen {
		store.RemoveStagingIfUnreferenced(old.LocalPath)
		hashes.RemoveFID(old.FID)
	}
	v.setLocalModTime(path, now)
	logging.L.InfofEvery("vfs.pending_created", time.Second, "[VFS] pending created op_id=%q path=%q parent=%q name=%q local=%q", pending.FID, path, parent.ID, name, localPath)
	return nil
}

// rotateFrozenGeneration replaces a frozen pending with a new mutable
// generation seeded with the old staging content, preserving write-at-offset
// semantics. The old pending stays current until the new staging is fully
// prepared; on any failure the new staging is removed and the old pending is
// left untouched. The old frozen staging survives for any in-flight upload.
// Parent/Name are reused from the old pending because the path already went
// through createLocked once.
func (v *VFS) rotateFrozenGeneration(path string, old PendingUpload) (PendingUpload, error) {
	return v.rotateFrozenGenerationWithStore(path, old, v.uploads)
}

func (v *VFS) rotateFrozenGenerationWithStore(path string, old PendingUpload, store *upload.Domain) (PendingUpload, error) {
	fid := upload.NewStagingFID(path)
	localPath, err := store.CreateStaging(fid)
	if err != nil {
		return PendingUpload{}, err
	}
	// Build the new generation's identity first so the copy can feed the hash
	// tracker; otherwise its upload snapshot re-reads the whole staging file.
	pending := PendingUpload{
		Path:      path,
		FID:       fid,
		ParentID:  old.ParentID,
		Name:      old.Name,
		LocalPath: localPath,
	}
	size, err := upload.CopyStagingContent(old.LocalPath, localPath, v.stagingHashFeed(pending))
	if err != nil {
		_ = store.RemoveStaging(localPath)
		return PendingUpload{}, err
	}
	now := util.Now()
	pending.Size = size
	pending.ModTime = now.UnixNano()
	if err := store.SavePending(pending); err != nil {
		_ = store.RemoveStaging(localPath)
		return PendingUpload{}, err
	}
	v.setLocalModTime(path, now)
	return pending, nil
}

// appendsToFrozenGeneration reports whether a write can land in the frozen
// generation in place instead of rotating to a fresh staging file.
//
// A claimed generation is read through drive.NewLocalReadOnlyFileSourceWithHashes,
// which binds the source to (path, size), so the upload publishes exactly the
// bytes below that size and never reads past it. Bytes written at or beyond the
// claimed size therefore cannot reach the in-flight upload, and copying the
// whole file to protect a prefix that nobody reads is pure waste: a large append
// that outlives one upload quiet window would otherwise rewrite the file once
// per upload cycle. Anything below the frozen size still rotates, because those
// bytes are the ones being published.
//
// A recorded replacement candidate keeps the conservative path: the candidate
// holds the frozen generation's bytes, and a switch that is already under way
// must not see the staging file it was built from grow underneath it.
func appendsToFrozenGeneration(pending PendingUpload, off int64, n int) bool {
	return pending.Frozen &&
		pending.UploadStarted &&
		pending.ReplaceUpload == nil &&
		n > 0 &&
		off >= pending.Size
}

// writeTarget returns the pending generation a write must land in. A frozen
// generation that no upload has started reading is revived in place: the copy
// into a fresh generation exists only to keep the bytes an in-flight upload
// streams immutable, so paying for it earlier rewrites the whole staging file
// for nothing - and a generation whose upload is merely scheduled is often
// replaced before it is ever read. Measured on real write patterns (16 KiB
// chunks, flush per round): 16 rounds wrote 8.5x and 64 rounds 32.5x the
// logical bytes, both rotating every time. Once an upload has claimed the
// generation, the write rotates to a new file exactly as it did before.
func (v *VFS) writeTarget(store *upload.Domain, path string, pending PendingUpload) (PendingUpload, error) {
	if reused, ok := store.TryReuseFrozen(pending); ok {
		logging.L.DebugfEvery("vfs.reuse_frozen_staging", time.Second, "[VFS] reuse frozen staging generation op_id=%q path=%q size=%d local=%q", reused.FID, path, reused.Size, reused.LocalPath)
		return reused, nil
	}
	// The copy is the only whole-file cost left in the write path, so make it
	// countable: reason says which refusal forced it, and the running totals let
	// a session be judged by the last line instead of by grepping every event.
	// The line is rate limited because a burst of copies is already a
	// pathological I/O pattern and the counters are cumulative, so a suppressed
	// event is still accounted for by the next line.
	reason := frozenCopyReason(pending)
	started := time.Now()
	next, err := v.rotateFrozenGenerationWithStore(path, pending, store)
	elapsed := time.Since(started).Round(time.Microsecond)
	if err != nil {
		logging.L.WarnfEvery("vfs.frozen_copy_failed", time.Second, "[VFS] frozen generation copy failed op_id=%q path=%q reason=%s size=%d duration=%s err=%v", pending.FID, path, reason, pending.Size, elapsed, err)
		return next, err
	}
	copied := pending.Size
	copies := v.stagingCopies.Add(1)
	total := v.stagingCopyBytes.Add(uint64(copied))
	logging.L.InfofEvery("vfs.frozen_copy", time.Second, "[VFS] frozen generation copied op_id=%q path=%q reason=%s bytes=%d duration=%s copies=%d bytes_total=%d", pending.FID, path, reason, copied, elapsed, copies, total)
	return next, nil
}

// frozenCopyReason names why TryReuseFrozenStaging refused to revive the
// generation in place. It mirrors that method's conditions so the log stays
// accurate without widening the store API: a refusal it does not model (the
// record moved on between the caller's read and the lookup) falls through to
// record_moved.
func frozenCopyReason(pending PendingUpload) string {
	switch {
	case pending.ReplaceUpload != nil:
		return "replacement_candidate"
	case pending.PermanentFail:
		return "permanent_failure"
	case pending.UploadStarted:
		return "claimed"
	case !pending.Frozen:
		return "unfrozen"
	default:
		return "record_moved"
	}
}

func (v *VFS) WriteAt(ctx context.Context, path string, data []byte, off int64) (n int, err error) {
	v.subtreeMu.RLock()
	defer v.subtreeMu.RUnlock()
	defer func() { v.recordHealthResult(drive.HealthOpWrite, err) }()
	path = vfstypes.CleanVirtualPath(path)
	unlock := v.lockPath(path)
	defer unlock()
	store := v.uploads
	hashes := newVFSUploadWriteHashTracker(v.uploads, v.driver)
	pending, err := pendingUploadFromWriteStore(store, path)
	if err != nil {
		entry, exists, resolveErr := v.existingFileForWrite(ctx, path)
		if resolveErr != nil {
			return 0, resolveErr
		}
		if exists {
			v.invalidateReadCache(entry)
			logging.L.InfofEvery("vfs.stage_existing_for_write", time.Second, "[VFS] staging existing file for write path=%q id=%q size=%d", path, entry.ID, entry.Size)
			if err := v.stageExisting(ctx, path); err != nil {
				return 0, err
			}
		} else {
			if err := v.createLocked(ctx, path); err != nil {
				return 0, err
			}
		}
		pending, err = pendingUploadFromWriteStore(store, path)
		if err != nil {
			return 0, err
		}
	}
	if pending.Frozen && !appendsToFrozenGeneration(pending, off, len(data)) {
		pending, err = v.writeTarget(store, path, pending)
		if err != nil {
			return 0, err
		}
	} else if pending.Frozen {
		logging.L.DebugfEvery("vfs.append_frozen_generation", time.Second, "[VFS] append past claimed generation op_id=%q path=%q off=%d len=%d claimed=%d", pending.FID, path, off, len(data), pending.Size)
	}
	n, err = store.WriteStagingAt(pending.LocalPath, data, off)
	if err != nil {
		return n, err
	}
	hashes.Write(pending, data[:n], off)
	if writtenEnd := off + int64(n); writtenEnd > pending.Size {
		pending.Size = writtenEnd
	}
	now := util.Now()
	pending.ModTime = now.UnixNano()
	store.UpdatePendingTransient(pending)
	v.setLocalModTime(path, now)
	logging.L.DebugfEvery("vfs.write_staged", time.Second, "[VFS] write staged op_id=%q path=%q off=%d len=%d written=%d size=%d local=%q", pending.FID, path, off, len(data), n, pending.Size, pending.LocalPath)
	return n, nil
}

func (v *VFS) Flush(ctx context.Context, path string) (err error) {
	v.subtreeMu.RLock()
	defer v.subtreeMu.RUnlock()
	defer func() { v.recordHealthResult(drive.HealthOpWrite, err) }()
	path = vfstypes.CleanVirtualPath(path)
	unlock := v.lockPath(path)
	defer unlock()
	store := v.uploads
	pending, err := pendingUploadFromWriteStore(store, path)
	if err != nil {
		logging.L.DebugfEvery("vfs.flush_ignored", time.Second, "[VFS] flush ignored without pending path=%q", path)
		return nil
	}
	if err := store.SyncStaging(pending.LocalPath); err != nil {
		return err
	}
	size, err := store.StagingSize(pending.LocalPath)
	if err != nil {
		return err
	}
	pending.Size = size
	if sourceHashes, ok := v.uploads.SnapshotHashes(pending, requiredUploadSnapshotHashes(v.driver)); ok {
		pending.SourceHashes = sourceHashes
	}
	pending.Frozen = true
	if pending.ModTime == 0 {
		now := util.Now()
		pending.ModTime = now.UnixNano()
		v.setLocalModTime(path, now)
	}
	if err := store.SavePending(pending); err != nil {
		return err
	}
	if latest, ok := store.PendingByPath(path); ok {
		pending = latest
	}
	delay := v.uploads.DefaultDelay()
	if pending.Size == 0 && delay < zeroByteUploadDebounceDelay {
		delay = zeroByteUploadDebounceDelay
	}
	if v.enqueueAfter(pending, delay) {
		logging.L.InfofEvery("vfs.flush_queued", time.Second, "[VFS] flush queued upload op_id=%q path=%q name=%q size=%d local=%q delay=%s", pending.FID, pending.Path, pending.Name, pending.Size, pending.LocalPath, delay)
	} else {
		logging.L.InfofEvery("vfs.flush_deferred", time.Second, "[VFS] flush deferred upload until Start op_id=%q path=%q name=%q size=%d local=%q", pending.FID, pending.Path, pending.Name, pending.Size, pending.LocalPath)
	}
	return nil
}

// Upload accepts a resumable byte stream in order: offset zero creates or
// restarts the staging generation, every later offset must equal the accepted
// size, and nothing is published until Flush. It satisfies UploadWriter so
// CLI, syncer and gateway clients share one in-process upload shape.
func (v *VFS) Upload(ctx context.Context, path string, offset int64, r io.Reader) (int64, error) {
	if offset < 0 {
		return 0, fmt.Errorf("vfs: upload offset must be non-negative")
	}
	path = vfstypes.CleanVirtualPath(path)
	if offset == 0 {
		if err := v.Create(ctx, path); err != nil {
			return 0, err
		}
	} else {
		entry, err := v.Stat(ctx, path)
		if err != nil {
			return 0, err
		}
		if entry.Size != offset {
			return 0, fmt.Errorf("vfs: upload offset %d does not match the accepted size %d", offset, entry.Size)
		}
	}
	buf := make([]byte, 256<<10)
	accepted := offset
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			written, err := v.WriteAt(ctx, path, buf[:n], accepted)
			if err != nil {
				return accepted, err
			}
			accepted += int64(written)
			if written != n {
				return accepted, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return accepted, nil
		}
		if readErr != nil {
			return accepted, readErr
		}
	}
}

func (v *VFS) Truncate(ctx context.Context, path string, size int64) (err error) {
	v.subtreeMu.RLock()
	defer v.subtreeMu.RUnlock()
	defer func() { v.recordHealthResult(drive.HealthOpWrite, err) }()
	if size < 0 {
		return fmt.Errorf("vfs: truncate size must be non-negative")
	}
	path = vfstypes.CleanVirtualPath(path)
	unlock := v.lockPath(path)
	defer unlock()
	store := v.uploads
	hashes := newVFSUploadWriteHashTracker(v.uploads, v.driver)
	pending, err := pendingUploadFromWriteStore(store, path)
	if err != nil {
		if err := v.stageExisting(ctx, path); err != nil {
			return err
		}
		pending, err = pendingUploadFromWriteStore(store, path)
		if err != nil {
			return err
		}
	}
	if pending.Frozen {
		pending, err = v.writeTarget(store, path, pending)
		if err != nil {
			return err
		}
	}
	if err := store.TruncateStaging(pending.LocalPath, size); err != nil {
		return err
	}
	hashes.Dirty(pending)
	pending.Size = size
	now := util.Now()
	pending.ModTime = now.UnixNano()
	v.setLocalModTime(path, now)
	if entry, err := v.resolve(ctx, path); err == nil && !entry.IsDir {
		v.invalidateReadCache(entry)
	}
	return store.SavePending(pending)
}

// existingFileForWrite reports whether path currently resolves to a regular
// file that a write must stage before modifying. Only a definitive NotFound
// means "does not exist": every other resolve error is returned unchanged so a
// transient listing failure can never replace remote content with an empty
// staging file. A directory is rejected with ErrIsDir.
func (v *VFS) existingFileForWrite(ctx context.Context, path string) (drive.Entry, bool, error) {
	entry, err := v.resolve(ctx, path)
	if err != nil {
		if errors.Is(err, drive.ErrNotFound) {
			return drive.Entry{}, false, nil
		}
		return drive.Entry{}, false, err
	}
	if entry.IsDir {
		return drive.Entry{}, false, fmt.Errorf("%w: %s", ErrIsDir, path)
	}
	return entry, true, nil
}

func (v *VFS) stageExisting(ctx context.Context, path string) error {
	return v.stageExistingWithStore(ctx, path, v.uploads)
}

func (v *VFS) stageExistingWithStore(ctx context.Context, path string, store *upload.Domain) error {
	return v.stageExistingWithDeps(ctx, path, store, newVFSUploadWriteRemote(v))
}

func (v *VFS) stageExistingWithDeps(ctx context.Context, path string, store *upload.Domain, remote uploadWriteRemote) error {
	parent, name, err := remote.Parent(ctx, path)
	if err != nil {
		return err
	}
	fid := upload.NewStagingFID(path)
	localPath, err := store.CreateStaging(fid)
	if err != nil {
		return err
	}
	// From here on, every error path must drop the staging file so failed
	// stages do not leave orphans in the upload directory. A failed cleanup
	// still leaves an orphan, so surface it in the logs.
	dropStaging := func() {
		if err := store.RemoveStaging(localPath); err != nil {
			logging.L.Warnf("[VFS] remove staging file failed op_id=%q path=%q err=%v", fid, path, err)
		}
	}
	modTime := util.Now()
	// The pending identity is known before the content is copied, so the copy
	// can feed the write-path hash tracker directly. Otherwise the upload
	// snapshot has to re-read the whole staging file later just to hash it.
	pending := PendingUpload{
		Path:      path,
		FID:       fid,
		ParentID:  parent.ID,
		Name:      name,
		LocalPath: localPath,
	}
	entry, resolveErr := remote.Resolve(ctx, path)
	switch {
	case resolveErr == nil && entry.IsDir:
		dropStaging()
		return fmt.Errorf("%w: %s", ErrIsDir, path)
	case resolveErr != nil && !errors.Is(resolveErr, drive.ErrNotFound):
		// A transient resolve/list failure does not prove the remote file is
		// gone. Treat it as an error so the caller cannot upload an empty or
		// partial staging file over the existing content.
		dropStaging()
		return resolveErr
	case resolveErr == nil:
		if !entry.ModTime.IsZero() {
			modTime = entry.ModTime
		}
		rc, err := remote.Read(ctx, entry)
		if err != nil {
			dropStaging()
			return err
		}
		f, err := os.OpenFile(localPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			dropStaging()
			return err
		}
		// Hash the remote bytes while they are copied into staging, so Flush
		// can serve pending.SourceHashes without re-reading the staged file.
		_, copyErr := upload.CopyStagingStream(f, rc, v.stagingHashFeed(pending))
		closeErr := f.Close()
		rc.Close()
		if copyErr != nil {
			dropStaging()
			return copyErr
		}
		if closeErr != nil {
			dropStaging()
			return closeErr
		}
	}
	size, err := store.StagingSize(localPath)
	if err != nil {
		dropStaging()
		return err
	}
	pending.Size = size
	pending.ModTime = modTime.UnixNano()
	if err := store.SavePending(pending); err != nil {
		dropStaging()
		return err
	}
	logging.L.InfofEvery("vfs.existing_file_staged", time.Second, "[VFS] existing file staged op_id=%q path=%q parent=%q name=%q size=%d local=%q", pending.FID, path, parent.ID, name, size, localPath)
	return nil
}

// stagingHashFeed starts hash tracking for a staging generation and returns a
// callback that feeds copied chunks into the write-path tracker, so Flush can
// serve pending.SourceHashes without re-reading the staged file. Offsets follow
// the bytes actually written, which keeps the tracker's sequential invariant
// intact: any later out-of-sequence write (or truncate) marks it dirty and the
// upload snapshot falls back to hashing the file. Only the in-memory tracker is
// fed, so after a crash the safe "no hashes, hash the file" path still applies.
func (v *VFS) stagingHashFeed(pending PendingUpload) func(chunk []byte, off int64) {
	algorithms := requiredUploadSnapshotHashes(v.driver)
	v.uploads.StartHashes(pending, algorithms)
	return func(chunk []byte, off int64) {
		v.uploads.WriteHashes(pending, chunk, off, algorithms)
	}
}

func (v *VFS) SetModTime(ctx context.Context, path string, modTime time.Time) (err error) {
	defer func() { v.recordHealthResult(drive.HealthOpWrite, err) }()
	path = vfstypes.CleanVirtualPath(path)
	if modTime.IsZero() {
		return nil
	}
	unlock := v.lockPath(path)
	defer unlock()
	store := v.uploads
	if _, err := pendingUploadFromWriteStore(store, path); err == nil {
		v.setLocalModTime(path, modTime)
		return nil
	}
	if entry, err := v.resolve(ctx, path); err != nil {
		return err
	} else {
		view.NewRuntime(v.view).CommitEntryLocalModTime(path, entry, modTime)
	}
	return nil
}
