package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/config"
	"github.com/yinzhenyu/qrypt/pkg/control"
	"github.com/yinzhenyu/qrypt/pkg/core/internal/credentials"
	"github.com/yinzhenyu/qrypt/pkg/crypt"
	"github.com/yinzhenyu/qrypt/pkg/drive"
	"github.com/yinzhenyu/qrypt/pkg/logging"
	"github.com/yinzhenyu/qrypt/pkg/task"
	"github.com/yinzhenyu/qrypt/pkg/util"
	"github.com/yinzhenyu/qrypt/pkg/vfs"
	"github.com/yinzhenyu/qrypt/pkg/vfs/diagnostics"
)

type Options struct {
	ConfigPath     string
	Runtime        RuntimeLayout
	MountName      string
	ForceNamespace bool
	ReadChunkLimit int
	UploadSources  UploadSourceProvider
	// Bandwidth overrides the config [bandwidth] section when set (CLI flags).
	Bandwidth *config.BandwidthLimits
	// DebugListen explicitly selects a debug endpoint for the caller. CLI mount
	// supplies the built-in local endpoint; Mobile disables automatic startup
	// and starts its loopback HTTP endpoint explicitly.
	DebugListen string
	// DisableDebugAutoStart prevents config-driven debug startup. Mobile uses
	// this because it owns the explicit loopback debug server lifecycle.
	DisableDebugAutoStart bool
	// ControlListen starts the local mutable command server when non-empty.
	// Control is never enabled implicitly by the debug configuration.
	ControlListen string
	// ProbeListen starts the active test/benchmark server when non-empty.
	ProbeListen string
	// Owner opts this entry point into the single-writer ownership contract.
	// Production CLI runtimes set it; embedded runtimes (mobile) leave it nil
	// because the host process already owns its state root.
	Owner *OwnerOptions
	// MountHost hosts FUSE sessions inside this Core process. The desktop
	// composition root injects the pkg/mount implementation; embedded runtimes
	// leave it nil so cgofuse never enters their binary.
	MountHost MountHost
	// LazyMounts opens namespace mounts on first access instead of at open
	// time. The resident Core sets this so a cold `fs` command pays Init and
	// root-resolve only for the mount its path touches; embedded and
	// single-mount runtimes keep eager initialization.
	LazyMounts bool
}

type UploadSourceProvider interface {
	OpenUploadSource(ctx context.Context, token string, offset int64) (io.ReadCloser, error)
}

type Core struct {
	fs                 BuiltFileSystem
	cleanup            func()
	configPath         string
	startedAt          time.Time
	runtimeLayout      RuntimeLayout
	readCacheDir       string
	listCacheDir       string
	thumbnailDir       string
	thumbnailMax       int64
	uploadDir          string
	defaultUploadMount string
	defaultUploadPath  string
	// uploadStreamPollInterval overrides how often stream tasks observe
	// their cloud upload records; zero means defaultUploadStreamPollInterval.
	uploadStreamPollInterval time.Duration
	debugServer              *control.Server
	controlServer            *control.CommandServer
	opStore                  *control.OperationStore
	opHandleStore            *control.OperationHandleStore
	probeServer              *control.Server
	// tasksMu guards the lazy construction of tasks. Recovery runs inside
	// newTaskManager and starts runners that read the task back, so a second
	// concurrent taskManager() call must wait for the first to publish it
	// instead of building a duplicate manager and store.
	tasksMu        sync.Mutex
	tasks          *task.Manager
	uploadSources  UploadSourceProvider
	readChunkLimit int
	vfsCancel      context.CancelFunc
	// mountNames is the set of configured mount names a named FUSE view may
	// select. mounts hosts the sessions; both are nil/empty for runtimes
	// without a MountHost.
	mountNames map[string]struct{}
	mounts     *mountManager
	// mountContentDedup records, per mount name, whether the mount is
	// encrypted with content_dedup. Direct uploads only precompute whole-file
	// source hashes for such mounts; the plaintext SHA-256 is required to
	// derive the dedup nonce (crypt nonceForSource). Mounts without it skip
	// the pre-upload full read and let their backend compute any hashes the
	// protocol needs inline.
	mountContentDedup  map[string]bool
	uploadDestinations uploadDestinationReservations
	streamsMu          sync.Mutex
	downloadStreams    map[string]*downloadStreamBatch
	uploadStreams      map[string]*uploadStreamBatch
	// fuseMountPoint is the local mount point the Core's own FUSE tree is
	// exposed at, when configured. Offline fetch maps a destination inside it
	// back to the namespace so the write goes through the destination mount
	// instead of recursing through FUSE.
	fuseMountPoint string
	// offlinePollInterval overrides the offline provider observation interval.
	// Zero means defaultOfflinePollInterval; tests inject a short interval.
	offlinePollInterval time.Duration
	// offlineMissingWindow overrides how long a disappeared provider task is
	// given to re-resolve its destination. Zero means the default.
	offlineMissingWindow time.Duration
	// shareLinkOpTimeout overrides how long a synchronous share-link operation
	// may take before it reports share_timeout. Zero means the default.
	shareLinkOpTimeout time.Duration
	// shareCreateMu serializes share task creation so active de-duplication and
	// keyed idempotency cannot both miss each other.
	shareCreateMu sync.Mutex
	// sharePollInterval and shareVerifyInterval override the share runner's
	// provider-save poll and destination-verification intervals. Zero means
	// the defaults; tests inject short intervals.
	sharePollInterval   time.Duration
	shareVerifyInterval time.Duration
	// offlineMu guards offlineActive, the task ids whose offline runner is
	// executing. Recovery and retry consult it to avoid two runners.
	offlineMu     sync.Mutex
	offlineActive map[string]struct{}
	// offlineCreateMu serializes the active de-duplication lookup with the
	// task submission. Without it two simultaneous matching requests could
	// both observe "no active task" and create two provider tasks.
	offlineCreateMu sync.Mutex
	// shutdownMu guards shutdownHandler, the process-loop callback invoked by
	// a control shutdown request. Embedders without a process loop leave it nil
	// and the endpoint reports that shutdown is unsupported.
	shutdownMu      sync.Mutex
	shutdownHandler func()
}

type RuntimeLayout struct {
	RootDir      string
	RunDir       string
	ConfigDir    string
	ReadCacheDir string
	ListCacheDir string
	ThumbnailDir string
	UploadDir    string
	StateDir     string
	DriverDir    string
	LogDir       string
	TmpDir       string
}

func Open(ctx context.Context, opts Options) (*Core, error) {
	if opts.ConfigPath == "" {
		return nil, fmt.Errorf("core: config path required")
	}
	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if opts.Runtime.RunDir == "" {
		opts.Runtime.RunDir = RuntimeRunDir(opts.ConfigPath, cfg)
	}
	return OpenConfig(ctx, cfg, opts)
}

// OpenConfig opens a Core from an already loaded configuration. Composition
// roots such as the mount command use this when they have already resolved
// the config and need the Core to own the complete runtime lifecycle.
func OpenConfig(ctx context.Context, cfg *config.Config, opts Options) (*Core, error) {
	if cfg == nil {
		return nil, fmt.Errorf("core: config required")
	}
	runtime := NewStorageLayout(cfg, opts.Runtime)
	if err := ensureRuntimeLayout(runtime); err != nil {
		return nil, err
	}
	if err := initRuntimeLogger(cfg, runtime); err != nil {
		return nil, err
	}
	fs, cleanup, err := BuildFileSystem(ctx, cfg, opts)
	if err != nil {
		return nil, err
	}
	// The VFS upload workers derive from this context; keep our own cancel
	// so Close stops them even when the caller passed a background context
	// (mobile session layer). Callers who cancel their own context also
	// stop the workers, and cancel is idempotent.
	vfsCtx, vfsCancel := context.WithCancel(ctx)
	fs.Start(vfsCtx)
	// An unset thumbnail_cache.max_size falls back to the default; an
	// explicit "0" disables thumbnail caching (thumbnail.go short-circuits
	// on thumbnailMax <= 0).
	thumbnailMax := cfg.ThumbnailCache.MaxSizeBytes()
	if cfg.ThumbnailCache.MaxSize == "" {
		thumbnailMax = 256 << 20
	}
	readChunkLimit := opts.ReadChunkLimit
	if readChunkLimit <= 0 {
		readChunkLimit = DefaultReadChunkLimit
	}
	c := &Core{fs: fs, cleanup: cleanup, configPath: opts.ConfigPath, startedAt: time.Now().UTC(), runtimeLayout: runtime, readCacheDir: runtime.ReadCacheDir, listCacheDir: runtime.ListCacheDir, thumbnailDir: runtime.ThumbnailDir, thumbnailMax: thumbnailMax, uploadDir: runtime.UploadDir, defaultUploadMount: cfg.Upload.DefaultMount, defaultUploadPath: cfg.Upload.DefaultPath, uploadSources: opts.UploadSources, readChunkLimit: readChunkLimit, mountContentDedup: contentDedupByMount(cfg), fuseMountPoint: cfg.EffectiveMountPoint(), vfsCancel: vfsCancel}
	c.tasks = c.newTaskManager()
	names := make([]string, 0, len(cfg.Mounts))
	for _, mountCfg := range cfg.Mounts {
		names = append(names, mountCfg.Name)
	}
	c.mountNames = configuredMountNames(names)
	c.mounts = newMountManager(opts.MountHost)
	if !opts.DisableDebugAutoStart {
		debugListen := opts.DebugListen
		if debugListen == "" && cfg.Debug.Enabled {
			debugListen = DebugSocketPath(cfg, runtime)
		}
		if debugListen != "" {
			if err := c.StartDebugServer(ctx, debugListen); err != nil {
				// A previous process may still hold the debug socket (e.g. a
				// sticky service restarted after the app was relaunched). Debug
				// is a diagnostics-only surface: log and continue with a working
				// core instead of failing the whole open.
				logging.L.Warnf("core: debug server on %s failed: %v (continuing without debug server)", debugListen, err)
			}
		}
	}
	if opts.ControlListen != "" {
		if err := c.StartControlServer(ctx, opts.ControlListen); err != nil {
			_ = c.Close(context.Background())
			return nil, err
		}
	}
	if opts.ProbeListen != "" {
		if err := c.StartProbeServer(ctx, opts.ProbeListen); err != nil {
			_ = c.Close(context.Background())
			return nil, err
		}
	}
	return c, nil
}

func (c *Core) FileSystem() vfs.FileSystem {
	if c == nil {
		return nil
	}
	return c.fs
}

func (c *Core) Stat(ctx context.Context, path string) (drive.Entry, error) {
	if c == nil || c.fs == nil {
		return drive.Entry{}, fmt.Errorf("core: closed")
	}
	return c.fs.Stat(ctx, path)
}

func (c *Core) List(ctx context.Context, path string) ([]drive.Entry, error) {
	if c == nil || c.fs == nil {
		return nil, fmt.Errorf("core: closed")
	}
	return c.fs.List(ctx, path)
}

// ListPage returns a deterministic slice of a directory listing (sorted by
// name) with a cursor for incremental browsing. limit <= 0 returns the whole
// listing.
//
// ListPage is the legacy VFS-typed API, kept source-compatible for existing
// callers. Client-facing code should use ListPageClient, which returns the
// core-owned ListPageResult contract instead of the VFS implementation type.
func (c *Core) ListPage(ctx context.Context, path, cursor string, limit int) (vfs.ListPageResult, error) {
	if c == nil || c.fs == nil {
		return vfs.ListPageResult{}, fmt.Errorf("core: closed")
	}
	pager, ok := c.fs.(vfs.ListPager)
	if !vfs.HasCapability(c.fs, vfs.CapabilityListPage) || !ok {
		return vfs.ListPageResult{}, fmt.Errorf("core: list paging unsupported")
	}
	return pager.ListPage(ctx, path, cursor, limit)
}

func (c *Core) Mkdir(ctx context.Context, path string) (drive.Entry, error) {
	if c == nil || c.fs == nil {
		return drive.Entry{}, fmt.Errorf("core: closed")
	}
	return c.fs.Mkdir(ctx, path)
}

func (c *Core) Rename(ctx context.Context, oldPath, newPath string) error {
	if c == nil || c.fs == nil {
		return fmt.Errorf("core: closed")
	}
	return c.fs.Rename(ctx, oldPath, newPath)
}

// RefreshPath clears the directory listing cache for path.
func (c *Core) RefreshPath(path string) {
	if c == nil || c.fs == nil {
		return
	}
	c.fs.RefreshPath(path)
}

func (c *Core) Remove(ctx context.Context, path string) error {
	if c == nil || c.fs == nil {
		return fmt.Errorf("core: closed")
	}
	item, err := c.fs.Stat(ctx, path)
	if err != nil {
		return err
	}
	if item.IsDir {
		return c.fs.RemoveDir(ctx, path)
	}
	return c.fs.Remove(ctx, path)
}

// Capabilities reports which operations are allowed on a path.
//
// Capabilities is the legacy VFS-typed API, kept source-compatible for
// existing callers. Client-facing code should use CapabilitiesClient, which
// returns the core-owned CapabilityInfo contract instead of the VFS
// implementation type.
func (c *Core) Capabilities(ctx context.Context, path string) (vfs.CapabilityInfo, error) {
	if c == nil || c.fs == nil {
		return vfs.CapabilityInfo{}, fmt.Errorf("core: closed")
	}
	reporter, ok := c.fs.(vfs.CapabilityReporter)
	if !vfs.HasCapability(c.fs, vfs.CapabilityPathCapabilities) || !ok {
		return vfs.CapabilityInfo{}, fmt.Errorf("core: capability query unavailable")
	}
	return reporter.CapabilitiesForPath(ctx, path)
}

// Mounts reports the mounted filesystem domains.
//
// Mounts is the legacy VFS-typed API, kept source-compatible for existing
// callers. Client-facing code should use MountsClient, which returns the
// core-owned MountInfo contract instead of the VFS implementation type.
func (c *Core) Mounts() ([]vfs.MountInfo, error) {
	if c == nil || c.fs == nil {
		return nil, fmt.Errorf("core: closed")
	}
	reporter, ok := c.fs.(vfs.MountReporter)
	if !vfs.HasCapability(c.fs, vfs.CapabilityMountReport) || !ok {
		return nil, fmt.Errorf("core: mount query unavailable")
	}
	mounts := reporter.Mounts()
	out := make([]vfs.MountInfo, len(mounts))
	copy(out, mounts)
	return out, nil
}

func (c *Core) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	var errs []error
	// Stop accepting new debug/control requests before tearing down the
	// filesystem and task manager. This prevents a late local request from
	// racing with the resources it observes or mutates.
	if err := c.StopControlServer(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := c.StopDebugServer(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := c.StopProbeServer(ctx); err != nil {
		errs = append(errs, err)
	}
	// Detach every hosted FUSE session before the filesystem stops: the kernel
	// may keep delivering callbacks until the session is gone.
	if c.mounts != nil {
		c.mounts.closeAll(ctx)
	}
	// The task manager owns long-running goroutines (stream pollers, batch
	// runners) whose contexts derive from the manager, not from any
	// caller-passed context; close it even when no cleanup is registered
	// (directly constructed cores used by tests).
	c.tasksMu.Lock()
	tasks := c.tasks
	c.tasksMu.Unlock()
	if tasks != nil {
		tasks.Close()
	}
	// Stop the VFS workers even if the caller's context is still alive
	// (e.g. a background context from the mobile session layer).
	if c.vfsCancel != nil {
		c.vfsCancel()
	}
	// Wait for the filesystem to finish tearing down (workers, journal and
	// staging writes, read-cache flush) before releasing external resources.
	// Cancelling the context only triggers an ASYNCHRONOUS Close via the
	// Start hook; waiting here gives the same guarantee as an explicit
	// Close: after Core.Close returns, no filesystem-owned goroutine writes
	// to the storage directories.
	//
	// If the filesystem did not finish (ctx deadline or cancel), DO NOT
	// clean up external resources while its workers may still write to
	// them, and keep c.fs so the caller can retry Close later. Teardown
	// keeps running in the background and a retried Close waits for it.
	if fs := c.fs; fs != nil {
		if err := fs.Close(ctx); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	if c.cleanup != nil {
		c.cleanup()
		c.cleanup = nil
	}
	c.fs = nil
	return errors.Join(errs...)
}

func DriverNames() []string {
	return drive.Names()
}

func DriverSchema(name string) []drive.ParamDef {
	return drive.ParamSchema(name)
}

func DriverNamesJSON() (string, error) {
	return marshalJSON(DriverNames())
}

func DriverSchemaJSON(name string) (string, error) {
	return marshalJSON(DriverSchema(name))
}

// BuiltFileSystem is the filesystem surface BuildFileSystem returns. It is
// the vfs mount contract (file operations, lifecycle, path refresh, task
// source) plus the upload and debug-observation surfaces the CLI relies on
// when waiting for async work; every build path - single VFS or Namespace -
// satisfies it.
type BuiltFileSystem interface {
	vfs.MountedFileSystem
	vfs.UploadInspector
	diagnostics.DebugSnapshotProvider
}

// ReadStream opens a bounded-memory sequential reader when the filesystem
// provides the optional streaming surface.
func (c *Core) ReadStream(ctx context.Context, path string) (io.ReadCloser, error) {
	if c == nil || c.fs == nil {
		return nil, fmt.Errorf("core: closed")
	}
	streamer, ok := c.fs.(vfs.StreamReader)
	if !vfs.HasCapability(c.fs, vfs.CapabilityStreamRead) || !ok {
		return nil, fmt.Errorf("core: sequential read stream unsupported")
	}
	return streamer.ReadStream(ctx, path)
}

// ReleaseReadSession forgets access-pattern state associated with a mobile
// or mounted open-file handle.
func (c *Core) ReleaseReadSession(sessionID uint64) {
	if c == nil || c.fs == nil {
		return
	}
	if !vfs.HasCapability(c.fs, vfs.CapabilityReleaseReadSession) {
		return
	}
	if releaser, ok := c.fs.(vfs.ReadSessionReleaser); ok {
		releaser.ReleaseReadSession(sessionID)
	}
}

func BuildFileSystem(ctx context.Context, cfg *config.Config, opts Options) (BuiltFileSystem, func(), error) {
	// Global config problems (version, bandwidth, mount names, upload
	// defaults) abort the open; mount-scoped problems are handled per mount
	// in buildNamespace so one broken mount cannot block the others.
	if err := config.ValidateGlobal(cfg); err != nil {
		return nil, nil, err
	}
	limits, err := cfg.EffectiveBandwidthLimits()
	if err != nil {
		return nil, nil, err
	}
	if opts.Bandwidth != nil {
		limits = *opts.Bandwidth
	}
	layout := NewStorageLayout(cfg, opts.Runtime)
	// The ownership lock must be held before the VFS is built and started: the
	// VFS starts upload workers and replays the journal, which is the exact
	// double-writer behaviour the lock exists to prevent.
	release, err := acquireOwnerLock(opts, layout)
	if err != nil {
		return nil, nil, err
	}
	fs, cleanup, err := buildNamespace(ctx, cfg, layout, bandwidthLimiter(limits), opts)
	if err != nil {
		release()
		return nil, nil, err
	}
	return fs, func() {
		cleanup()
		release()
	}, nil
}

func bandwidthLimiter(limits config.BandwidthLimits) *drive.BandwidthLimiter {
	return drive.NewBandwidthLimiter(drive.BandwidthLimits{
		DownloadBytesPerSecond: limits.DownloadBytesPerSecond,
		UploadBytesPerSecond:   limits.UploadBytesPerSecond,
	})
}

func EffectiveCacheDir(cfg *config.Config, runtime RuntimeLayout) string {
	return NewStorageLayout(cfg, runtime).ReadCacheDir
}

func DefaultCacheDir() string {
	return filepath.Join(qryptHomeDir(), "cache")
}

func DefaultRunDir() string {
	return filepath.Join(qryptHomeDir(), "run")
}

// DebugSocketPath returns the built-in local debug endpoint for a runtime.
func DebugSocketPath(cfg *config.Config, runtime RuntimeLayout) string {
	return runtimeEndpoint(NewStorageLayout(cfg, runtime).RunDir, "debug")
}

func ControlSocketPath(cfg *config.Config, runtime RuntimeLayout) string {
	return runtimeEndpoint(NewStorageLayout(cfg, runtime).RunDir, "control")
}

func ProbeSocketPath(cfg *config.Config, runtime RuntimeLayout) string {
	return runtimeEndpoint(NewStorageLayout(cfg, runtime).RunDir, "probe")
}

// RuntimeRunDir returns the per-configuration runtime directory used for
// built-in local endpoints. Explicit storage roots and QRYPT_HOME retain their
// existing process-wide isolation semantics; otherwise separate config files
// get separate run directories under the writable application runtime base
// (~/.qrypt/run). The config file's own directory is never used: qrypt must
// work with a read-only config such as /etc/qrypt.toml.
func RuntimeRunDir(configPath string, cfg *config.Config) string {
	if home := strings.TrimSpace(os.Getenv("QRYPT_HOME")); home != "" {
		return filepath.Join(filepath.Clean(util.ExpandHome(home)), "run")
	}
	if cfg != nil && strings.TrimSpace(cfg.Storage.WorkDir) != "" {
		return filepath.Join(util.ExpandHome(cfg.Storage.WorkDir), "run")
	}
	if strings.TrimSpace(configPath) != "" {
		absolute, err := filepath.Abs(util.ExpandHome(configPath))
		if err == nil {
			key := sha256.Sum256([]byte(absolute))
			return filepath.Join(DefaultRunDir(), hex.EncodeToString(key[:6]))
		}
	}
	return DefaultRunDir()
}

func DefaultUploadDir() string {
	return filepath.Join(qryptHomeDir(), "upload")
}

func DefaultStateDir() string {
	return filepath.Join(qryptHomeDir(), "state")
}

// qryptHomeDir returns the qrypt data root. It defaults to ~/.qrypt but can
// be redirected with QRYPT_HOME so portable installs and test runs never
// touch the user's real state.
func qryptHomeDir() string {
	if home := strings.TrimSpace(os.Getenv("QRYPT_HOME")); home != "" {
		return filepath.Clean(util.ExpandHome(home))
	}
	return util.ExpandHome("~/.qrypt")
}

func NewStorageLayout(cfg *config.Config, runtime RuntimeLayout) RuntimeLayout {
	storage := config.StorageConfig{}
	if cfg != nil {
		storage = cfg.Storage
	}
	workDir := ""
	if home := strings.TrimSpace(os.Getenv("QRYPT_HOME")); home != "" {
		// QRYPT_HOME is the process-wide isolation/portable-install override;
		// no configured child directory may escape it.
		storage = config.StorageConfig{}
		workDir = filepath.Clean(util.ExpandHome(home))
	} else {
		workDir = util.ExpandHome(storage.WorkDir)
		if workDir == "" {
			workDir = qryptHomeDir()
		}
	}
	readCacheDir := util.ExpandHome(storage.ReadCacheDir)
	if readCacheDir == "" {
		readCacheDir = filepath.Join(workDir, "cache", "read")
	}
	thumbnailDir := util.ExpandHome(storage.ThumbnailCacheDir)
	if thumbnailDir == "" {
		thumbnailDir = filepath.Join(workDir, "cache", "thumbnail")
	}
	listCacheDir := util.ExpandHome(storage.ListCacheDir)
	if listCacheDir == "" {
		listCacheDir = filepath.Join(workDir, "cache", "lists")
	}
	uploadDir := util.ExpandHome(storage.UploadDir)
	if uploadDir == "" {
		uploadDir = filepath.Join(workDir, "upload")
	}
	stateDir := util.ExpandHome(storage.StateDir)
	if stateDir == "" {
		stateDir = filepath.Join(workDir, "state")
	}
	logDir := util.ExpandHome(storage.LogDir)
	if logDir == "" {
		logDir = filepath.Join(workDir, "logs")
	}
	tmpDir := util.ExpandHome(storage.TmpDir)
	if tmpDir == "" {
		tmpDir = filepath.Join(workDir, "tmp")
	}
	layout := RuntimeLayout{
		RootDir:      workDir,
		RunDir:       filepath.Join(workDir, "run"),
		ReadCacheDir: readCacheDir,
		ListCacheDir: listCacheDir,
		ThumbnailDir: thumbnailDir,
		UploadDir:    uploadDir,
		StateDir:     stateDir,
		DriverDir:    filepath.Join(stateDir, "driver"),
		LogDir:       logDir,
		TmpDir:       tmpDir,
	}
	return mergeRuntimeLayout(layout, runtime)
}

func mergeRuntimeLayout(base, override RuntimeLayout) RuntimeLayout {
	if override.RootDir != "" {
		base.RootDir = util.ExpandHome(override.RootDir)
	}
	if override.RunDir != "" {
		base.RunDir = util.ExpandHome(override.RunDir)
	}
	if override.ConfigDir != "" {
		base.ConfigDir = util.ExpandHome(override.ConfigDir)
	}
	if override.ReadCacheDir != "" {
		base.ReadCacheDir = util.ExpandHome(override.ReadCacheDir)
	}
	if override.ListCacheDir != "" {
		base.ListCacheDir = util.ExpandHome(override.ListCacheDir)
	}
	if override.ThumbnailDir != "" {
		base.ThumbnailDir = util.ExpandHome(override.ThumbnailDir)
	}
	if override.UploadDir != "" {
		base.UploadDir = util.ExpandHome(override.UploadDir)
	}
	if override.StateDir != "" {
		base.StateDir = util.ExpandHome(override.StateDir)
	}
	if override.DriverDir != "" {
		base.DriverDir = util.ExpandHome(override.DriverDir)
	} else if override.StateDir != "" {
		base.DriverDir = filepath.Join(base.StateDir, "driver")
	}
	if override.LogDir != "" {
		base.LogDir = util.ExpandHome(override.LogDir)
	}
	if override.TmpDir != "" {
		base.TmpDir = util.ExpandHome(override.TmpDir)
	}
	return base
}

func ensureRuntimeLayout(layout RuntimeLayout) error {
	for _, dir := range []string{layout.ConfigDir, layout.RunDir, layout.ReadCacheDir, layout.ListCacheDir, layout.ThumbnailDir, layout.UploadDir, layout.StateDir, layout.DriverDir, layout.LogDir, layout.TmpDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

type mountBuildResult struct {
	mount  vfs.Mount
	driver drive.Driver
	err    error
}

func buildNamespace(ctx context.Context, cfg *config.Config, layout RuntimeLayout, limiter *drive.BandwidthLimiter, opts Options) (BuiltFileSystem, func(), error) {
	credentialManager := credentials.Open(layout.StateDir)
	warnDuplicateCredentialAccounts(cfg, credentialManager)
	var mountConfigs []config.MountConfig
	var mountFailures []vfs.MountFailure
	for i, mountCfg := range cfg.Mounts {
		if opts.MountName != "" && mountCfg.Name != opts.MountName {
			continue
		}
		if err := config.ValidateMount(cfg, i, mountCfg); err != nil {
			logging.L.Warnf("config: mount %q failed validation, continuing with remaining mounts: %v", mountCfg.Name, err)
			mountFailures = append(mountFailures, vfs.MountFailure{Name: mountCfg.Name, Err: err})
			continue
		}
		mountConfigs = append(mountConfigs, mountCfg)
	}
	if len(mountConfigs) == 0 {
		if len(mountFailures) > 0 {
			errs := make([]error, 0, len(mountFailures))
			for _, failure := range mountFailures {
				errs = append(errs, failure.Err)
			}
			return nil, nil, fmt.Errorf("config: requested mounts failed: %w", errors.Join(errs...))
		}
		if opts.MountName != "" {
			return nil, nil, fmt.Errorf("config: mount %q not found", opts.MountName)
		}
		return nil, nil, fmt.Errorf("config: no mounts selected")
	}

	if opts.MountName != "" && !opts.ForceNamespace {
		result := buildMount(ctx, cfg, layout, limiter, credentialManager, mountConfigs[0])
		if result.err != nil {
			if result.driver != nil {
				dropAll(ctx, []drive.Driver{result.driver})
			}
			return nil, nil, fmt.Errorf("config: mount %q: %w", mountConfigs[0].Name, result.err)
		}
		fs := result.mount.FS
		opened, ok := fs.(BuiltFileSystem)
		if !ok {
			closeMounts([]vfs.Mount{result.mount})
			if result.driver != nil {
				dropAll(ctx, []drive.Driver{result.driver})
			}
			return nil, nil, fmt.Errorf("config: mount %q does not expose upload/diagnostics surfaces", mountConfigs[0].Name)
		}
		return opened, func() {
			flushReadCache(fs)
			closeMounts([]vfs.Mount{result.mount})
			if result.driver != nil {
				dropAll(ctx, []drive.Driver{result.driver})
			}
		}, nil
	}

	if !opts.LazyMounts {
		results := make([]mountBuildResult, len(mountConfigs))
		var wg sync.WaitGroup
		for i, mountCfg := range mountConfigs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = buildMount(ctx, cfg, layout, limiter, credentialManager, mountCfg)
			}()
		}
		wg.Wait()

		mounts := make([]vfs.Mount, 0, len(results))
		drivers := make([]drive.Driver, 0, len(results))
		var mountErrs []error
		for i, result := range results {
			if result.driver != nil {
				drivers = append(drivers, result.driver)
			}
			if result.mount.FS != nil {
				mounts = append(mounts, result.mount)
			}
			if result.err != nil {
				name := mountConfigs[i].Name
				logging.L.Warnf("config: mount %q failed, continuing with remaining mounts: %v", name, result.err)
				mountErrs = append(mountErrs, fmt.Errorf("config: mount %q: %w", name, result.err))
				mountFailures = append(mountFailures, vfs.MountFailure{Name: name, Err: result.err})
			}
		}
		if len(mounts) == 0 {
			// A single failing mount must not block the whole namespace: keep the
			// mounts that initialized and only fail the open when none did.
			closeMounts(mounts)
			dropAll(ctx, drivers)
			if len(mountErrs) == 1 {
				return nil, nil, mountErrs[0]
			}
			return nil, nil, fmt.Errorf("config: all mounts failed: %w", errors.Join(mountErrs...))
		}
		ns, err := vfs.NewNamespace(mounts)
		if err != nil {
			closeMounts(mounts)
			dropAll(ctx, drivers)
			return nil, nil, err
		}
		ns.SetMountFailures(mountFailures)
		return ns, func() {
			flushReadCache(ns)
			closeMounts(mounts)
			dropAll(ctx, drivers)
		}, nil
	}

	// Namespace mode: mounts are opened on first access, so a cold start pays
	// the driver Init and root-resolve cost only for the mount a command
	// actually touches. Root listing still knows every configured name.
	var lazyMu sync.Mutex
	var lazyDrivers []drive.Driver
	lazyMounts := make([]vfs.LazyMount, 0, len(mountConfigs))
	for _, mountCfg := range mountConfigs {
		mountCfg := mountCfg
		lazyMounts = append(lazyMounts, vfs.LazyMount{
			Name: mountCfg.Name,
			Open: func(openCtx context.Context) (*vfs.VFS, error) {
				result := buildMount(openCtx, cfg, layout, limiter, credentialManager, mountCfg)
				lazyMu.Lock()
				if result.driver != nil {
					lazyDrivers = append(lazyDrivers, result.driver)
				}
				lazyMu.Unlock()
				if result.err != nil {
					return nil, fmt.Errorf("config: mount %q: %w", mountCfg.Name, result.err)
				}
				fs, ok := result.mount.FS.(*vfs.VFS)
				if !ok {
					return nil, fmt.Errorf("config: mount %q does not expose a VFS instance", mountCfg.Name)
				}
				return fs, nil
			},
		})
	}
	ns, err := vfs.NewLazyNamespace(lazyMounts, mountFailures)
	if err != nil {
		return nil, nil, err
	}
	return ns, func() {
		flushReadCache(ns)
		_ = ns.Close(context.Background())
		lazyMu.Lock()
		drivers := append([]drive.Driver(nil), lazyDrivers...)
		lazyMu.Unlock()
		dropAll(ctx, drivers)
	}, nil
}

func buildMount(ctx context.Context, cfg *config.Config, layout RuntimeLayout, limiter *drive.BandwidthLimiter, credentialManager *credentials.Manager, mountCfg config.MountConfig) (result mountBuildResult) {
	params, err := cfg.ResolveMountParams(mountCfg)
	if err != nil {
		result.err = err
		return result
	}
	readCache := cfg.ReadCacheFor(mountCfg.Name)
	readOverride, err := mountCfg.Read.Override()
	if err != nil {
		result.err = err
		return result
	}
	upload := cfg.UploadFor(mountCfg.Name)
	mountReadCacheDir := filepath.Join(layout.ReadCacheDir, mountCfg.Name)
	mountUploadDir := filepath.Join(layout.UploadDir, mountCfg.Name)
	stateDir := driverStateDir(layout, mountCfg.Name)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		result.err = err
		return result
	}
	raw, err := drive.New(mountCfg.Type, params)
	if err != nil {
		result.err = err
		return result
	}
	result.driver = raw
	installDriverStateStore(raw, stateDir)
	if mountCfg.Credential != "" && credentialManager != nil {
		if cred, ok := cfg.CredentialFor(mountCfg.Credential); ok {
			if installer, ok := raw.(drive.CredentialSessionInstaller); ok {
				installer.InstallCredentialSession(credentialManager.Session(credentials.Spec{
					Name:       cred.Name,
					ParamsSeed: credentials.ParamsSeed(cred.Type, cred.Params),
				}))
			}
		}
	}
	if err := raw.Init(ctx); err != nil {
		result.err = err
		return result
	}
	rootID, err := resolveMountRootID(ctx, raw)
	if err != nil {
		result.err = fmt.Errorf("config: mount %s resolve root: %w", mountCfg.Name, err)
		return result
	}
	var drv = drive.WrapBandwidthLimitedDriver(raw, limiter)
	enc := cfg.EncryptionFor(mountCfg.Name)
	if enc.Password != "" {
		if err := enc.Validate(); err != nil {
			result.err = err
			return result
		}
		cp, err := crypt.NewRcloneCipherFromConfig(enc)
		if err != nil {
			result.err = err
			return result
		}
		drv = crypt.NewDriver(drv, cp, crypt.DriverOptions{ContentDedup: enc.ContentDedup})
	}
	listTTL, listMaxBytes, err := listCacheSettings(cfg, mountCfg)
	if err != nil {
		result.err = err
		return result
	}
	mountListCacheDir := filepath.Join(layout.ListCacheDir, mountCfg.Name)
	listIdentity := listCacheIdentity(cfg, mountCfg, rootID, enc)
	maxBytes := readCache.MaxSizeBytes()
	// An unset max_size falls back to the default; an explicit "0"
	// disables the read cache for this mount (the store short-circuits).
	if readCache.MaxSize == "" {
		maxBytes = 2 << 30
	}
	uploadDelay, err := config.ParseDuration(upload.UploadDelay)
	if err != nil {
		result.err = fmt.Errorf("config: mount %s invalid upload.upload_delay: %w", mountCfg.Name, err)
		return result
	}
	deleteDelay, err := config.ParseDuration(upload.DeleteDelay)
	if err != nil {
		result.err = fmt.Errorf("config: mount %s invalid upload.delete_delay: %w", mountCfg.Name, err)
		return result
	}
	if upload.UploadWorkers < 0 {
		result.err = fmt.Errorf("config: mount %s invalid upload.upload_workers: must be non-negative", mountCfg.Name)
		return result
	}
	fs, err := vfs.New(drv, vfs.Options{
		Name:              mountCfg.Name,
		ReadCacheDir:      mountReadCacheDir,
		UploadDir:         mountUploadDir,
		CacheMaxBytes:     maxBytes,
		RootID:            rootID,
		Encrypted:         enc.Password != "",
		TestEnabled:       mountCfg.TestEnabled,
		UploadDelay:       uploadDelay,
		UploadWorkers:     upload.UploadWorkers,
		DeleteDelay:       deleteDelay,
		Read:              readOverride,
		ListCacheDir:      mountListCacheDir,
		ListCacheTTL:      listTTL,
		ListCacheMaxBytes: listMaxBytes,
		ListCacheIdentity: listIdentity,
	})
	if err != nil {
		result.err = err
		return result
	}
	result.mount = vfs.Mount{Name: mountCfg.Name, FS: fs}
	return result
}

func resolveMountRootID(ctx context.Context, driver drive.Driver) (string, error) {
	if !drive.HasCapability(driver, drive.CapabilityPathResolver) {
		return "", nil
	}
	return driver.ResolvePath(ctx, "/")
}

// warnDuplicateCredentialAccounts logs when two configured credentials resolve
// to the same provider account. They would rotate independently, which defeats
// the shared-session model, so the operator should merge them into one entry.
func warnDuplicateCredentialAccounts(cfg *config.Config, manager *credentials.Manager) {
	seen := map[string]string{}
	for _, cred := range cfg.Credentials {
		session := manager.Session(credentials.Spec{
			Name:       cred.Name,
			ParamsSeed: credentials.ParamsSeed(cred.Type, cred.Params),
		})
		account := session.Snapshot().Account
		if account == "" {
			continue
		}
		key := cred.Type + "\x00" + account
		if other, ok := seen[key]; ok {
			logging.L.Warnf("[CORE] credentials %q and %q resolve to the same %s account; they rotate independently and should be merged", other, cred.Name, cred.Type)
			continue
		}
		seen[key] = cred.Name
	}
}

func driverStateDir(layout RuntimeLayout, mountName string) string {
	return filepath.Join(layout.DriverDir, mountName)
}

// contentDedupByMount returns, per mount name, whether the mount's encryption
// enables content_dedup (encryption with a password AND dedup). Only these
// mounts need whole-file plaintext hashes computed before a direct upload.
func contentDedupByMount(cfg *config.Config) map[string]bool {
	dedup := make(map[string]bool)
	if cfg == nil {
		return dedup
	}
	for _, mount := range cfg.Mounts {
		enc := cfg.EncryptionFor(mount.Name)
		dedup[mount.Name] = enc.Password != "" && enc.ContentDedup
	}
	return dedup
}

func installDriverStateStore(driver drive.Driver, stateDir string) {
	if installer, ok := driver.(drive.StateStoreInstaller); ok {
		_ = os.MkdirAll(stateDir, 0o700)
		installer.InstallStateStore(drive.NewFileStateStore(stateDir))
	}
}

func dropAll(ctx context.Context, drivers []drive.Driver) {
	for _, drv := range drivers {
		_ = drv.Drop(ctx)
	}
}

// closeMounts stops the background goroutines of VFS instances created so
// far. buildNamespace error paths call it before dropping drivers: vfs.New
// already started the read-cache writer, so leaking it would leave a
// goroutine behind on every failed namespace build.
func closeMounts(mounts []vfs.Mount) {
	for _, m := range mounts {
		if closer, ok := m.FS.(vfs.ReadCacheCloser); ok {
			_ = closer.CloseReadCache()
		}
	}
}

func initRuntimeLogger(cfg *config.Config, layout RuntimeLayout) error {
	if layout.LogDir == "" {
		return nil
	}
	level := "info"
	if cfg != nil && strings.TrimSpace(cfg.Logging.LogLevel) != "" {
		level = cfg.Logging.LogLevel
	}
	// Explicit log_file/error_file win; otherwise fall back to
	// <storage.log_dir>/qrypt.log and qrypt-error.log. layout.LogDir is the
	// expanded explicit log directory or the directory derived from work_dir,
	// so the defaults match the config layer's effective log paths.
	logFile := ""
	errFile := ""
	if cfg != nil {
		logFile = util.ExpandHome(cfg.EffectiveLogFile())
		errFile = util.ExpandHome(cfg.EffectiveErrorFile())
	}
	if logFile == "" {
		logFile = filepath.Join(layout.LogDir, "qrypt.log")
	}
	if errFile == "" {
		errFile = filepath.Join(layout.LogDir, "qrypt-error.log")
	}
	newLogger, err := logging.New(level, logFile, errFile, nil)
	if err != nil {
		return fmt.Errorf("initialize runtime logging: %w", err)
	}
	logging.ReplaceDefault(newLogger)
	logging.L.Infof("[CORE] runtime logging initialized")
	return nil
}

func marshalJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func JoinPath(parent, name string) string {
	parent = strings.TrimSpace(parent)
	if parent == "" {
		parent = "/"
	}
	if parent == "/" {
		return "/" + strings.Trim(name, "/")
	}
	return strings.TrimRight(parent, "/") + "/" + strings.Trim(name, "/")
}

func TimeoutContext(timeoutMS int) (context.Context, context.CancelFunc) {
	if timeoutMS <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), time.Duration(timeoutMS)*time.Millisecond)
}

func flushReadCache(fs any) {
	switch {
	case vfs.HasCapability(fs, vfs.CapabilityCloseReadCache):
		if err := fs.(vfs.ReadCacheCloser).CloseReadCache(); err != nil {
			logging.L.Warnf("[CACHE] close read cache failed: %v", err)
		}
	case vfs.HasCapability(fs, vfs.CapabilityFlushReadCache):
		if err := fs.(vfs.ReadCacheFlusher).FlushReadCache(); err != nil {
			logging.L.Warnf("[CACHE] flush read cache failed: %v", err)
		}
	}
}
