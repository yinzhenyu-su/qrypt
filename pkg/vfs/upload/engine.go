package upload

import (
	"context"
	"fmt"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/logging"
	"github.com/yinzhenyu/qrypt/pkg/util"
)

// EngineDeps wires the upload engine to VFS adapters.
type EngineDeps struct {
	Remote        RemoteOps
	Targets       *TargetIndex
	Observer      Observer
	Pending       Store
	Runtime       Runtime
	View          UploadView
	Invalidations InvalidationSink
	Snapshot      Snapshotter
	Faults        FaultController
}

// Engine executes pending uploads against a remote driver, reporting
// progress through the observer and maintaining the pending store.
type Engine struct {
	remote        RemoteOps
	targets       *TargetIndex
	observer      Observer
	pending       Store
	runtime       Runtime
	view          UploadView
	invalidations InvalidationSink
	snapshot      Snapshotter
	faults        FaultController
}

func NewEngine(deps EngineDeps) *Engine {
	targets := deps.Targets
	if targets == nil {
		targets = NewTargetIndex(DefaultTargetIndexTTL)
	}
	return &Engine{
		remote:        indexedRemoteOps{RemoteOps: deps.Remote, index: targets},
		targets:       targets,
		observer:      deps.Observer,
		pending:       deps.Pending,
		runtime:       deps.Runtime,
		view:          deps.View,
		invalidations: deps.Invalidations,
		snapshot:      deps.Snapshot,
		faults:        deps.Faults,
	}
}

func (e *Engine) Execute(ctx context.Context, pending PendingUpload) error {
	observer := e.observer
	pendingStore := e.pending
	runtime := e.runtime
	faults := e.faults
	// Claim the generation before reading any of its bytes. The write path
	// keeps a frozen generation reusable in place only while no upload has
	// claimed it, so this is the point where the staging file becomes
	// immutable; a record that moved on while the upload waited is superseded
	// here, one step earlier than the post-snapshot check below.
	claimed, ok := pendingStore.MarkUploadStarted(pending)
	if !ok {
		logging.L.InfofEvery("vfs.upload_superseded_before_start", time.Second, "[VFS] upload superseded before start op_id=%q path=%q size=%d local=%q", pending.FID, pending.Path, pending.Size, pending.LocalPath)
		pendingStore.RemoveStagingIfUnreferenced(pending.LocalPath)
		if latest, exists := pendingStore.UploadByPath(pending.Path); exists {
			runtime.RequeueIfFrozen(latest)
		}
		return nil
	}
	pending = claimed
	uploadStart := util.Now()
	logging.L.InfofEvery("vfs.upload_start", time.Second, "[VFS] upload start op_id=%q path=%q parent=%q name=%q size=%d local=%q retry=%d", pending.FID, pending.Path, pending.ParentID, pending.Name, pending.Size, pending.LocalPath, pending.RetryCount)
	observer.Start(pending)
	uploadFID := pending.FID
	if pending.UpdatedAt > 0 {
		queuedAt := time.Unix(0, pending.UpdatedAt)
		if uploadStart.After(queuedAt) {
			observer.Event(pending.Path, "queue_wait", queuedAt, 0, nil)
		}
	}
	observer.Extra(pending.Path, "local_path", pending.LocalPath)
	observer.Extra(pending.Path, "parent_id", pending.ParentID)
	finishState := SnapshotStateFailed
	finishErr := ""
	defer func() {
		if finishState == SnapshotStateCompleted || finishState == SnapshotStateSuperseded {
			runtime.ClearUploadHashes(uploadFID)
		}
		observer.Finish(pending.Path, finishState, finishErr)
	}()

	// Freeze the local file into an upload snapshot and confirm the pending
	// record is still current before touching the remote.
	observer.State(pending.Path, SnapshotStatePreparing)
	snapshot, ok, err := e.freezeSnapshot(pending)
	if err != nil {
		finishErr = err.Error()
		e.recordFailureUnlessCanceled(ctx, pending, err)
		return err
	}
	if !ok {
		return nil
	}
	var uploadName string
	var replaceExisting []drive.Entry
	needsReplace := false
	alreadyReplaced := false
	observer.State(pending.Path, "prepare_remote")
	phaseStart := util.Now()
	replaceUpload := pending.ReplaceUpload
	target, lease, cacheInfo, err := e.targets.prepare(ctx, e.remote, pending.ParentID, pending.Name, pending.FID, UploadReplacementID(replaceUpload))
	if err != nil {
		observer.Event(pending.Path, "prepare_remote", phaseStart, 0, map[string]any{"error": err.Error()})
		finishErr = err.Error()
		logging.L.Warnf("[VFS] upload remote preparation failed path=%q parent=%q name=%q err=%v", pending.Path, pending.ParentID, pending.Name, err)
		e.recordFailureUnlessCanceled(ctx, pending, err)
		return err
	} else {
		defer e.targets.release(lease)
		uploadName = target.UploadName
		replaceExisting = target.ReplaceExisting
		alreadyReplaced = target.AlreadyReplaced
		needsReplace = !alreadyReplaced && (replaceUpload != nil || len(replaceExisting) > 0)
		observer.Event(pending.Path, "prepare_remote", phaseStart, 0, map[string]any{"upload_name": uploadName, "replace_existing": len(replaceExisting), "replace_resume": replaceUpload != nil, "already_replaced": target.AlreadyReplaced, "parent_cache": cacheInfo.status, "parent_cache_age": cacheInfo.age.String()})
	}
	var entry drive.Entry
	if replaceUpload != nil {
		entry = UploadReplacementToEntry(*replaceUpload)
		if alreadyReplaced {
			entry.Name = pending.Name
		}
		uploadName = entry.Name
		observer.Metadata(pending.Path, entry.ID, nil)
	} else {
		observer.State(pending.Path, SnapshotStateUploading)
	}
	source := drive.NewLocalReadOnlyFileSourceWithHashes(snapshot.Path, pending.Size, snapshot.Hashes)
	progress := observerProgress{observer: observer, path: pending.Path}
	uploadCtx, uploadProgress, cleanupFault := faults.ApplyCancelFault(ctx, pending, progress, observer)
	if cleanupFault != nil {
		defer cleanupFault()
	}
	if replaceUpload == nil {
		phaseStart = util.Now()
		var err error
		entry, err = e.remote.PutSource(uploadCtx, drive.UploadRequest{
			ParentID: pending.ParentID,
			Name:     uploadName,
			Source:   source,
			Progress: uploadProgress,
			ModTime:  e.runtime.ModTimeFor(pending.Path),
		})
		observer.Metadata(pending.Path, entry.ID, nil)
		traceExtra := map[string]any{"entry_id": entry.ID}
		if err != nil {
			traceExtra["error"] = err.Error()
		}
		observer.Event(pending.Path, "driver_put_source", phaseStart, pending.Size, traceExtra)
		observer.HealthResult(drive.HealthOpUpload, err)
		if err != nil {
			finishErr = err.Error()
			e.recordFailureUnlessCanceled(ctx, pending, err)
			return err
		}
	}
	if entry.Name != "" && entry.Name != uploadName {
		// The provider stored the object under a different name than requested
		// (for example a conflict suffix appended after our pre-flight listing).
		// Publishing it would map the view to a name the backend does not use and
		// a later list would expose a duplicate/renamed entry. Roll the object back
		// and report a conflict so the retry re-prepares (and replaces) the name.
		logging.L.Warnf("[VFS] upload stored under a provider-adjusted name op_id=%q path=%q requested=%q stored=%q id=%q", pending.FID, pending.Path, uploadName, entry.Name, entry.ID)
		e.rollbackUploadedEntry(ctx, pending, entry)
		mismatchErr := fmt.Errorf("%w: vfs: upload was stored as %q instead of %q; the target name changed during upload", drive.ErrConflict, entry.Name, uploadName)
		finishErr = mismatchErr.Error()
		e.recordFailureUnlessCanceled(ctx, pending, mismatchErr)
		return mismatchErr
	}
	if err := validateUploadedEntry(entry, uploadName, pending.Size); err != nil {
		finishErr = err.Error()
		logging.L.Warnf("[VFS] upload returned invalid entry op_id=%q path=%q uploaded_id=%q err=%v", pending.FID, pending.Path, entry.ID, err)
		e.recordFailureUnlessCanceled(ctx, pending, err)
		return err
	}
	if len(replaceExisting) > 0 && pending.ReplaceUpload == nil {
		latest, ok, saveErr := pendingStore.RecordReplacementIfUnchanged(pending, UploadReplacementFromEntry(entry))
		if saveErr != nil {
			finishErr = saveErr.Error()
			logging.L.Warnf("[VFS] upload replace state save failed op_id=%q path=%q uploaded_id=%q err=%v", pending.FID, pending.Path, entry.ID, saveErr)
			e.recordFailureUnlessCanceled(ctx, pending, saveErr)
			return saveErr
		}
		if !ok {
			finishState = SnapshotStateSuperseded
			e.rollbackUploadedEntry(ctx, pending, entry)
			return nil
		}
		pending = latest
	}
	if latest, ok := pendingStore.UploadByPath(pending.Path); !ok || !SameUploadRecord(latest, pending) {
		finishState = SnapshotStateSuperseded
		logging.L.InfofEvery("vfs.upload_stale_committed", time.Second, "[VFS] upload committed stale version; removing uploaded replacement op_id=%q path=%q uploaded_id=%q", pending.FID, pending.Path, entry.ID)
		e.rollbackUploadedEntry(ctx, pending, entry)
		return nil
	}
	if needsReplace {
		observer.State(pending.Path, "replacing_existing")
		phaseStart = util.Now()
		renamed, err := replaceUploadedFile(ctx, e.remote, entry, replaceExisting, pending.Name)
		if err != nil {
			observer.Event(pending.Path, "replace_existing", phaseStart, 0, map[string]any{"error": err.Error(), "uploaded_id": entry.ID})
			finishErr = err.Error()
			logging.L.Warnf("[VFS] upload replace existing failed op_id=%q path=%q uploaded_id=%q name=%q err=%v", pending.FID, pending.Path, entry.ID, pending.Name, err)
			e.recordFailureUnlessCanceled(ctx, pending, err)
			return err
		}
		entry = renamed
		observer.Event(pending.Path, "replace_existing", phaseStart, 0, map[string]any{"uploaded_id": entry.ID, "replaced": len(replaceExisting)})
	}
	finishState, finishErr, err = e.finalizeUpload(ctx, pending, entry, snapshot, uploadStart)
	return err
}

func (e *Engine) recordFailureUnlessCanceled(ctx context.Context, pending PendingUpload, err error) {
	if ctx.Err() == nil {
		e.recordFailure(pending, err)
	}
}

// recordFailure persists a failed upload attempt on the pending record.
// Permanent failures are recorded without requeueing; retryable failures
// are requeued with the driver retry delay. When the pending record moved
// on the staging file is dropped. Returns false when the failure could
// not be recorded (save error or record moved on).
func (e *Engine) recordFailure(pending PendingUpload, err error) bool {
	permanent := uploadFailurePermanent(err)
	retryLimit := !permanent && pending.RetryCount >= maxUploadRetries
	if permanent || retryLimit {
		_, ok, saveErr := e.pending.RecordPermanentFailureIfUnchanged(pending, err)
		if saveErr != nil {
			logging.L.Warnf("[VFS] upload failed permanently and failure state save failed op_id=%q path=%q err=%v save_err=%v", pending.FID, pending.Path, err, saveErr)
			return false
		}
		if ok {
			if permanent {
				logging.L.WarnfEvery("vfs.upload_failed_permanent", time.Second, "[VFS] upload failed permanently; not retrying op_id=%q path=%q name=%q size=%d retry=%d err=%v", pending.FID, pending.Path, pending.Name, pending.Size, pending.RetryCount, err)
			} else {
				logging.L.WarnfEvery("vfs.upload_failed_retry_limit", time.Second, "[VFS] upload failed permanently after retry limit; save the file again to retry op_id=%q path=%q name=%q size=%d retry=%d err=%v", pending.FID, pending.Path, pending.Name, pending.Size, pending.RetryCount, err)
			}
		} else {
			e.pending.RemoveStagingIfUnreferenced(pending.LocalPath)
		}
		return ok
	}
	latest, ok, saveErr := e.pending.RecordFailureIfUnchanged(pending, err, e.runtime.RetryDelay(pending.RetryCount+1))
	if saveErr != nil {
		logging.L.Warnf("[VFS] upload failed and failure state save failed op_id=%q path=%q err=%v save_err=%v", pending.FID, pending.Path, err, saveErr)
		return false
	}
	if ok {
		// Schedule from now instead of from latest.NextAttemptAt: that bound is
		// anchored at the failure attempt, and the journal append that made the
		// failure durable can outlast the whole backoff, leaving it in the past.
		// Scheduling from it would then retry immediately.
		retryDelay := e.runtime.RetryDelay(latest.RetryCount)
		nextAttempt := util.Now().Add(retryDelay)
		logging.L.WarnfEvery("vfs.upload_failed_requeue", time.Second, "[VFS] upload failed; requeue op_id=%q path=%q name=%q size=%d retry=%d next_attempt=%d err=%v", latest.FID, latest.Path, latest.Name, latest.Size, latest.RetryCount, nextAttempt.UnixNano(), err)
		e.runtime.RequeueAfter(latest, retryDelay)
	} else {
		e.pending.RemoveStagingIfUnreferenced(pending.LocalPath)
	}
	return ok
}

// uploadFailurePermanent reports whether a failed upload attempt must not be
// retried. Drivers mark some failures with drive.NonRetryable, but the shared
// error categories already classify authentication, permission, invalid-input,
// unsupported and not-found failures as deterministic. A missing upload target
// (for example a deleted parent directory) cannot be fixed by retrying, so it
// must not accumulate retries forever. Unknown categories stay retryable: a
// transient condition should not strand accepted content, and maxUploadRetries
// bounds the noise.
func uploadFailurePermanent(err error) bool {
	if drive.IsNonRetryable(err) {
		return true
	}
	switch drive.ErrorCategory(err) {
	case drive.ErrorCategoryAuth,
		drive.ErrorCategoryPermission,
		drive.ErrorCategoryInvalidRequest,
		drive.ErrorCategoryUnsupported,
		drive.ErrorCategoryNotFound:
		return true
	default:
		return false
	}
}

// freezeSnapshot snapshots the pending local file and confirms the pending
// record is still current. ok=false means the upload was removed or
// superseded while snapshotting; staging is cleaned and the current pending
// is requeued if frozen.
func (e *Engine) freezeSnapshot(pending PendingUpload) (Snapshot, bool, error) {
	observer := e.observer
	phaseStart := util.Now()
	snapshot, err := e.snapshot.SnapshotPending(pending)
	hashNames := snapshotHashNames(snapshot.Hashes)
	hashSource := "snapshot"
	if snapshot.Incremental {
		hashSource = "incremental"
	}
	snapshotExtra := map[string]any{"hashes": hashNames, "hash_source": hashSource}
	if err != nil {
		snapshotExtra["error"] = err.Error()
	}
	observer.Metadata(pending.Path, "", hashNames)
	observer.Event(pending.Path, "snapshot_hash", phaseStart, pending.Size, snapshotExtra)
	if err != nil {
		logging.L.Warnf("[VFS] upload snapshot failed path=%q local=%q err=%v", pending.Path, pending.LocalPath, err)
		return Snapshot{}, false, err
	}
	if latest, ok := e.pending.UploadByPath(pending.Path); !ok {
		logging.L.DebugfEvery("vfs.skip_upload_removed_after_snapshot", time.Second, "[VFS] skip upload after snapshot; pending removed op_id=%q path=%q", pending.FID, pending.Path)
		e.pending.RemoveStagingIfUnreferenced(pending.LocalPath)
		return Snapshot{}, false, nil
	} else if !SameUploadRecord(latest, pending) {
		logging.L.InfofEvery("vfs.upload_superseded_after_snapshot", time.Second, "[VFS] upload superseded after snapshot op_id=%q path=%q old_size=%d new_size=%d", pending.FID, pending.Path, pending.Size, latest.Size)
		e.pending.RemoveStagingIfUnreferenced(pending.LocalPath)
		e.runtime.RequeueIfFrozen(latest)
		return Snapshot{}, false, nil
	}
	return snapshot, true, nil
}
