// Package vfs provides the platform-independent file API used by CLI, FUSE,
// and future mobile adapters.
package vfs

import (
	"context"
	"errors"
	"fmt"

	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/logging"
	"github.com/yinzhenyu/qrypt/pkg/util"
	"github.com/yinzhenyu/qrypt/pkg/vfs/faultinject"
	"github.com/yinzhenyu/qrypt/pkg/vfs/listcache"
	"github.com/yinzhenyu/qrypt/pkg/vfs/listing"
	"github.com/yinzhenyu/qrypt/pkg/vfs/observe"
	"github.com/yinzhenyu/qrypt/pkg/vfs/pathlock"
	"github.com/yinzhenyu/qrypt/pkg/vfs/read"
	"github.com/yinzhenyu/qrypt/pkg/vfs/upload"
	"github.com/yinzhenyu/qrypt/pkg/vfs/vfstypes"
	"github.com/yinzhenyu/qrypt/pkg/vfs/view"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const uploadDebounceDelay = 30 * time.Second
const zeroByteUploadDebounceDelay = 10 * time.Second
const defaultUploadWorkers = 4
const deleteDebounceDelay = 2 * time.Second

type Options struct {
	Name          string
	StorageDir    string
	ReadCacheDir  string
	UploadDir     string
	CacheMaxBytes int64
	RootID        string
	Encrypted     bool
	TestEnabled   bool
	UploadDelay   time.Duration
	UploadWorkers int
	DeleteDelay   time.Duration
	// ReadPolicy optionally overrides the driver's read scheduling defaults
	// for this mount. Nil keeps the driver profile unchanged.
	Read *drive.ReadOverride
	// ListCacheDir persists directory listings for this mount. Empty or a
	// non-positive ListCacheTTL disables the cache.
	ListCacheDir string
	// ListCacheTTL is how long a persisted listing may be served.
	ListCacheTTL time.Duration
	// ListCacheMaxBytes caps the persisted listings of this mount.
	ListCacheMaxBytes int64
	// ListCacheIdentity names the backend/root/account the listings belong
	// to; files written under another identity are discarded.
	ListCacheIdentity string
}

type VFS struct {
	driver        drive.Driver
	name          string
	healthTracker *drive.HealthTracker
	counters      *drive.Counters
	// stagingCopies/stagingCopyBytes count whole-staging-file copies the write
	// path had to make because a write could not land in the frozen generation
	// (a rewrite inside the published prefix, a recorded replacement candidate,
	// or an unclaimed generation that lost identity). They exist so the copy
	// cost can be read off the "frozen generation copied" log line instead of
	// being inferred from a profiler or from timing.
	stagingCopies    atomic.Uint64
	stagingCopyBytes atomic.Uint64
	rootID           string
	encrypted        bool
	testEnabled      bool
	readSource       *drive.ReadSource

	// Domain state is grouped by ownership: each runtime is initialized in
	// New, mutated only by its domain's code paths, and shut down by the VFS
	// lifecycle. activeDebug (single-state) and pathLocks (cross-domain)
	// stay top-level.
	view      *view.View
	listCache *listcache.Store
	// listGen advances on every committed mutation; persisted listings
	// record the generation observed before their fetch and are only
	// served while it still matches.
	listGen atomic.Uint64
	read    *readState
	reader  *read.Reader
	uploads *upload.Domain
	deletes *DeleteService
	listing *listingState
	lister  *listing.Lister
	// activeDebug tracks in-flight debug operations; it is the debug
	// domain's only top-level state (read history and upload debug live in
	// their domains).
	activeDebug *observe.ActiveStore
	faults      *faultinject.Registry
	readFaults  *faultinject.ReadFaultRegistry
	pathLocks   *pathlock.State
	// subtreeMu serializes directory removal (check through view commit)
	// against mutations that can introduce descendants. Ordinary writes take
	// a read lock so unrelated file writes remain concurrent.
	subtreeMu     sync.RWMutex
	invalidations invalidationState

	// done is closed when the VFS shuts down (Close or context cancel in
	// Start). The blocking upload-queue enqueue goroutine selects on it so
	// it cannot leak after the upload workers have exited.
	done chan struct{}
	// ctx is the lifecycle context from Start, kept so background tasks
	// (remote deletes, prefetch) derive from the owning context instead of
	// context.Background(). Stored atomically in Start: background tasks
	// (e.g. delayed-delete timers) read it without holding lifecycleMu.
	ctx atomic.Pointer[context.Context]
	// lifecycleMu serializes Start/Close state transitions; lifecycle
	// tracks the current phase. Start registers every worker while holding
	// the lock and teardown flips the state to closing under it, so a
	// concurrent Start can never add workers after teardown began waiting.
	lifecycleMu sync.Mutex
	lifecycle   lifecycleState
	// cancel cancels the lifecycle context; Close calls it first so upload
	// workers exit and in-flight remote operations abort. Nil until Start.
	cancel context.CancelFunc
	// workerWG tracks the upload workers started by Start. Close waits for
	// it so no worker outlives the VFS.
	workerWG sync.WaitGroup
	// closeOnce makes Close idempotent; closeErr holds the first Close's
	// error (nil until the first Close completes) and is safe to read after
	// any Close call returns.
	closeOnce sync.Once
	closeErr  error
	// closeDone is closed when Close has finished tearing down background
	// workers; callers and tests can wait on it.
	closeDone chan struct{}
}

type lifecycleState uint8

const (
	lifecycleNew lifecycleState = iota
	lifecycleRunning
	lifecycleClosing
	lifecycleClosed
)

func New(driver drive.Driver, opts Options) (*VFS, error) {
	if opts.Name == "" {
		opts.Name = "default"
	}
	if opts.RootID == "" {
		opts.RootID = "0"
	}
	if opts.UploadDelay == 0 {
		opts.UploadDelay = uploadDebounceDelay
	}
	if opts.UploadWorkers <= 0 {
		opts.UploadWorkers = defaultUploadWorkers
	}
	if opts.DeleteDelay == 0 {
		opts.DeleteDelay = deleteDebounceDelay
	}
	readCacheDir := opts.ReadCacheDir
	uploadDir := opts.UploadDir
	if readCacheDir == "" {
		readCacheDir = filepath.Join(opts.StorageDir, "reading")
	}
	if uploadDir == "" {
		uploadDir = opts.StorageDir
	}
	stores, err := newStores(opts.Name, uploadDir, readCacheDir, opts.CacheMaxBytes)
	if err != nil {
		return nil, err
	}
	listStore, err := listcache.NewStore(opts.ListCacheDir, opts.Name, opts.ListCacheIdentity, opts.ListCacheTTL, opts.ListCacheMaxBytes)
	if err != nil {
		_ = stores.Close()
		return nil, err
	}
	source, err := drive.NewReadSource(driver, opts.Read)
	if err != nil {
		_ = stores.Close()
		if listStore != nil {
			_ = listStore.Close()
		}
		return nil, err
	}
	now := util.Now()
	overlay, deleteState := view.NewOverlayDelayedDeleteState()
	vs := view.NewView(opts.RootID, now, overlay)
	done := make(chan struct{})
	v := &VFS{
		driver:        driver,
		name:          opts.Name,
		listCache:     listStore,
		healthTracker: drive.NewHealthTracker(drive.DefaultHealthWindow, drive.DefaultMaxEvents),
		counters:      &drive.Counters{},
		rootID:        opts.RootID,
		encrypted:     opts.Encrypted,
		testEnabled:   opts.TestEnabled,
		readSource:    source,
		done:          done,
		view:          vs,
		read:          read.NewState(stores.readCacheStore),
		deletes:       newDeleteService(deleteState, opts.DeleteDelay),
		listing:       listing.NewState(),
		activeDebug:   observe.NewActiveStore(opts.Name),
		faults:        faultinject.NewRegistry(0),
		readFaults:    faultinject.NewReadFaultRegistry(),
		pathLocks:     pathlock.New(),
		closeDone:     make(chan struct{}),
	}
	v.uploads = newUploadDomain(v, stores.uploadStore, opts, done)
	readCache := stores.readCacheStore
	v.reader = read.NewReader(read.ReaderDeps{
		Host:     newVFSReadHost(v),
		State:    v.read,
		Observer: newVFSReadObserver(v.read, v.activeDebug),
		Health:   vfsReadHealth{tracker: v.healthTracker},
		Counters: v.counters,

		Source:     source,
		ReadFaults: v.readFaults,
		// Without a durable read cache a seek can never reuse its window, so
		// fetch the exact range instead of a chunk-aligned one.
		ExactSeekReads: readCache == nil || readCache.Disabled(),
	})
	v.lister = listing.NewLister(listing.ListerDeps{
		Remote:    newVFSListingRemote(v),
		View:      newVFSListingView(v),
		State:     v.listing,
		Health:    vfsListingHealth{tracker: v.healthTracker},
		ListCache: vfsListCache{store: listStore, gen: &v.listGen},
	})
	return v, nil
}

// ReadSourceForPath exposes the mounted source, including its shared admission budget.
func (v *VFS) ReadSourceForPath(string) *drive.ReadSource { return v.readSource }
func (v *VFS) ReadSourceForMount(name string) *drive.ReadSource {
	if name != "" && name != v.name {
		return nil
	}
	return v.readSource
}

// Start launches the upload workers and resumes pending uploads.
//
// Lifecycle ownership: the FIRST context passed to Start owns the VFS
// lifecycle. Later Start calls are no-ops - they do not start a second set
// of workers, do not re-run resume (which would double-schedule pending
// uploads) and do not register a second shutdown hook. A different context
// passed to a second Start is ignored: cancelling it does not stop the
// VFS. Once Start has been called, the instance runs until Close (or the
// owning context cancelling, which triggers Close) - build a new VFS to
// restart.
func (v *VFS) Start(ctx context.Context) {
	v.lifecycleMu.Lock()
	if v.lifecycle != lifecycleNew {
		// Already running, or teardown already began/ended: never start a
		// second set of workers, and never start workers on an instance
		// being (or already) closed.
		v.lifecycleMu.Unlock()
		return
	}
	v.lifecycle = lifecycleRunning
	ctx, cancel := context.WithCancel(ctx)
	v.ctx.Store(&ctx)
	v.cancel = cancel
	// Register every worker under the lifecycle lock so a concurrent
	// teardown that flips the state to closing and starts waiting sees a
	// complete WaitGroup (no Add after Wait).
	for i := 0; i < v.uploads.WorkerCount(); i++ {
		v.workerWG.Add(1)
		go func() {
			defer v.workerWG.Done()
			v.uploadWorker(ctx)
		}()
	}
	v.lifecycleMu.Unlock()

	// Resume only while still running: a concurrent Close that already
	// flipped the state would otherwise receive new scheduled work it no
	// longer owns. (The upload service's own stopped flag makes the worst
	// case a discarded timer, never a leak.)
	v.lifecycleMu.Lock()
	running := v.lifecycle == lifecycleRunning
	v.lifecycleMu.Unlock()
	if running {
		v.Resume(ctx)
	}
	// Graceful stop: when the owning context is cancelled (or Close is
	// called directly), stop the upload/delete timers, wait for the
	// upload workers, and close the read-cache writer so no background
	// goroutine outlives the VFS. Close is idempotent, so an explicit
	// Close call racing this hook is safe.
	context.AfterFunc(ctx, func() { _ = v.Close(context.Background()) })
}

// Close shuts down the VFS and waits for all background work to finish.
//
// It is idempotent: the first call starts the teardown and later calls
// return the same result. Close can be called before Start (it tears down
// construction-time resources such as the read-cache writer) and after the
// owning context was cancelled (the Start hook calls Close itself), and it
// can race Start or the context-cancel hook safely: Start and Close are
// serialized by the lifecycle lock, so Close never tears down under a
// Start that is still adding workers.
//
// Close stops accepting new background work, cancels the lifecycle context
// (upload workers exit, in-flight remote operations abort), stops
// upload scheduling/delete timers, waits for upload workers to exit,
// and closes the read-cache writer, flushing queued
// writes. Teardown runs in a single background flow: Close returns when it
// completes, or early with ctx.Err() if ctx is done first - the teardown
// keeps running and a later Close call waits for it to finish.
func (v *VFS) Close(ctx context.Context) error {
	v.closeOnce.Do(func() {
		go v.teardown()
	})
	select {
	case <-v.closeDone:
		return v.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// teardown is the single background flow that releases all VFS resources.
// It is started once by the first Close call and always runs to completion;
// Close callers may time out and return early, but teardown is never
// aborted.
func (v *VFS) teardown() {
	v.lifecycleMu.Lock()
	switch v.lifecycle {
	case lifecycleNew:
		// Never started: no workers exist, but operations accepted before
		// Start may already have armed delayed-delete timers (Remove does not
		// require a running lifecycle). Stop them so a closed VFS cannot
		// delete remote content later, then close the construction-time
		// read-cache writer.
		v.lifecycle = lifecycleClosed
		v.lifecycleMu.Unlock()
		v.uploads.Close()
		v.deletes.Close()
		// done is not closed here: no worker or enqueue goroutine can exist
		// before Start (Flush defers scheduling), and tests use done to model
		// shutdown directly. Closing it here would double-close that channel.
		var errs []error
		if v.readSource != nil {
			errs = append(errs, v.readSource.Close())
		}
		if err := v.read.Close(); err != nil {
			errs = append(errs, err)
		}
		if v.listCache != nil {
			errs = append(errs, v.listCache.Close())
		}
		v.closeErr = errors.Join(errs...)
		close(v.closeDone)
		return
	case lifecycleRunning:
		// Flip to closing under the lock: a concurrent Start sees non-New
		// and cannot Add workers after we start waiting.
		v.lifecycle = lifecycleClosing
		v.lifecycleMu.Unlock()
	case lifecycleClosing, lifecycleClosed:
		// closeOnce makes teardown single-flight; this is defensive.
		v.lifecycleMu.Unlock()
		return
	}

	if v.cancel != nil {
		v.cancel()
	}
	v.uploads.Close()
	v.deletes.Close()
	close(v.done)
	v.workerWG.Wait()
	v.uploads.Wait()
	var errs []error
	if v.readSource != nil {
		errs = append(errs, v.readSource.Close())
	}
	if err := v.read.Close(); err != nil {
		errs = append(errs, err)
	}
	if v.listCache != nil {
		errs = append(errs, v.listCache.Close())
	}
	v.closeErr = errors.Join(errs...)
	v.lifecycleMu.Lock()
	v.lifecycle = lifecycleClosed
	v.lifecycleMu.Unlock()
	close(v.closeDone)
}

func (v *VFS) StartDirectoryPrefetch(ctx context.Context) {
	if !v.lister.StartDirPrefetch(ctx) {
		return
	}

	go func() {
		select {
		case <-ctx.Done():
			return
		default:
		}
		start := time.Now()
		entries, err := v.lister.ListNoPrefetch(ctx, "/")
		if err != nil {
			if ctx.Err() == nil {
				logging.L.DebugfEvery("vfs.dir_prefetch_root_failed", time.Second, "[PREFETCH] root list failed path=%q dur=%s err=%v", "/", time.Since(start), err)
			}
			return
		}
		logging.L.DebugfEvery("vfs.dir_prefetch_root_complete", time.Second, "[PREFETCH] root list complete path=%q entries=%d dur=%s", "/", len(entries), time.Since(start))
		v.lister.ScheduleDirPrefetch(ctx, "/", entries)
	}()
}

func (v *VFS) Stat(ctx context.Context, path string) (entry drive.Entry, err error) {
	defer func() { v.recordHealthResult(drive.HealthOpStat, err) }()
	path = vfstypes.CleanVirtualPath(path)
	if pending, err := v.pendingUpload(path); err == nil {
		entry := drive.Entry{
			ID:        pending.FID,
			ParentID:  pending.ParentID,
			Name:      pending.Name,
			IsDir:     false,
			Size:      pending.Size,
			ModTime:   pendingModTime(pending),
			UpdatedAt: pendingModTime(pending),
		}
		return v.applyLocalModTime(path, entry), nil
	}
	entry, err = v.resolve(ctx, path)
	if err != nil {
		return drive.Entry{}, err
	}
	return v.applyLocalModTime(path, entry), nil
}

func (v *VFS) FlushReadCache() error {
	return v.read.FlushReadCache()
}

// InvalidateListCache drops both the in-memory and the persisted listing for
// one directory so the next listing refetches from the backend.
func (v *VFS) InvalidateListCache(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean := vfstypes.CleanVirtualPath(path)
	if v.listCache != nil {
		v.listCache.Delete(clean)
	}
	v.view.InvalidateList(clean)
	v.view.ClearRecentLocalDir(clean)
	// Bump the generation so an in-flight listing that started before this
	// invalidation cannot persist or commit the pre-invalidation entries.
	v.listGen.Add(1)
	return nil
}

func (v *VFS) ClearReadCache() error {
	err := v.read.ClearReadCache()
	if v.listCache != nil {
		err = errors.Join(err, v.listCache.Clear())
	}
	return err
}

func (v *VFS) ClearReadCacheForMount(name string) error {
	if name != "" && vfstypes.CleanMountName(name) != vfstypes.CleanMountName(v.name) {
		return fmt.Errorf("vfs: unknown mount %q", name)
	}
	return v.ClearReadCache()
}

func (v *VFS) CloseReadCache() error {
	return v.read.CloseReadCache()
}

func (v *VFS) recordHealthResult(op string, err error) {
	v.healthTracker.RecordResult(op, err)
}

func (v *VFS) Space(ctx context.Context) (drive.Space, error) {
	return newVFSDriverRuntime(v.driver, v.testEnabled).Space(ctx)
}

// invalidateReadCache drops a file's cached read chunks (glossary: 读缓存失效).
func (v *VFS) invalidateReadCache(entry drive.Entry) {
	if entry.ID == "" {
		return
	}
	if cacheKey := v.readCacheKey(entry); cacheKey != "" {
		v.read.InvalidateFile(cacheKey)
	}
	v.read.InvalidateFile(entry.ID)
}

func (v *VFS) pendingUpload(path string) (PendingUpload, error) {
	return pendingUploadFromWriteStore(v.uploads, path)
}

func (v *VFS) lockPath(path string) func() {
	return v.pathLocks.Lock(vfstypes.CleanVirtualPath(path))
}

// CleanVirtualPath normalizes qrypt virtual paths to absolute slash paths.
// The implementation lives in vfstypes (shared with the vfs sub-packages).
func CleanVirtualPath(path string) string {
	return vfstypes.CleanVirtualPath(path)
}

// IsNotFound reports whether err represents a missing virtual or remote path.
// The sentinel chain is the single source of truth: drivers wrap
// drive.ErrNotFound (via drive.HTTPError on 404 responses or explicitly), and
// vfs aliases it. No string matching — a bare "not found" text without the
// sentinel is not classified as missing. The implementation lives in
// vfstypes (drive.ErrNotFound == ErrNotFound).
func IsNotFound(err error) bool {
	return vfstypes.IsNotFound(err)
}
