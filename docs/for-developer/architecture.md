# Architecture

The target ownership rules and migration acceptance criteria are defined in
[Package Boundaries](package-boundaries.md). This document describes the
runtime architecture; when current code is still being migrated, the boundary
contract is authoritative for new dependencies.

qrypt is organized as a small set of layers with one-way dependencies. The
main rule is that cloud-drive details stay below `pkg/drive`, filesystem
semantics stay in `pkg/vfs`, and platform mount details stay in
`pkg/mount`.

## Layers

```text
Mobile app
  -> pkg/mobile (gomobile-safe API, sessions, handles, JSON envelopes)
  -> pkg/core (reusable business engine and runtime composition root)
  -> pkg/vfs (provider-independent filesystem semantics)
  -> pkg/drive (backend contracts and capability model)

cmd/qrypt
  -> internal/cli (commands and desktop runtime integration)
  -> pkg/core / pkg/vfs

pkg/drivers/<name>
  -> pkg/drive

pkg/drivers/all
  bundled driver registration imported by client composition roots

pkg/mount
  FUSE callback adapter and platform mount lifecycle over pkg/vfs

pkg/control
  local debug/command HTTP transports hosted by pkg/core or internal/cli

pkg/crypt
  rclone-compatible encryption wrapper around pkg/drive.Driver
```

Arrows show compile-time dependency direction. In particular, `pkg/mobile`
depends on `pkg/core`; they are not peer layers, and `pkg/core` never depends
on `pkg/mobile`. Provider drivers must not import VFS, mount, control, or CLI
packages. VFS and mount code must not import concrete provider packages. These
direct dependency and ownership rules are enforced automatically from Go
package metadata and declarations by
`scripts/ci/check-arch.sh` in CI (every PR); when the boundary is violated the
build fails.

### Reusable Support Packages

Reusable support packages live in `pkg` when public packages need them. These
packages should remain narrow and avoid depending on higher runtime layers:

- `pkg/config` — configuration model shared by `pkg/core` and `internal/cli`
- `pkg/logging` — logger singleton used across runtime layers
- `pkg/util` — filesystem, OS, size-formatting, and NTP-backed time helpers;
  files use `fileutil_`, `osutil_`, and `timeutil_` prefixes to keep the
  utility domains visible
- `pkg/util` — retry policies
- `pkg/drive` — driver contracts plus shared HTTP error classification and
  redacted diagnostic snippets
- `pkg/drivers/internal/driverutil` — driver trace buffers and metric field
  helpers
- `pkg/drivers/internal/driverutil/httpclient`, `pkg/drivers/internal/driverutil/httputil`, `pkg/drivers/internal/driverutil/uploadsession`
  — driver HTTP plumbing (request/response, transport, upload sessions)
- `pkg/vfs/drivecopy` — driver-level direct copy (single-file and directory),
  shared by the sync executor, `pkg/core`, and the CLI; the debug server calls
  through the same helpers
- `pkg/contracttest` — the driver contract/benchmark harness (spec
  registry, fixture, xfer/fstest runners, benchmark reports). The probe server
  schedules these through the exported `Specs()` registry; the CLI's
  `probe test`/`probe bench` commands consume the same report types

`pkg/control` owns only local HTTP transport and route encoding. Its debug
server is read-only; its command server is the separately constructed mutable
surface. The sync executor's dependency policy must not include it;
`pkg/core` and `internal/cli` are its host and client and may. Driver-level copy logic lives in
`pkg/vfs/drivecopy`, contract harnesses in `pkg/contracttest` — never
back in `pkg/control`.

### VFS domain packages (`pkg/vfs/*`)

`pkg/vfs` is the public filesystem facade (VFS/Namespace API and stable file
capabilities). Its implementation
lives in `pkg/vfs` sub-packages, one per domain; `pkg/vfs` wires them
together and holds one owner object per domain rather than the domain's
individual runtime collaborators:

- `readbudget` — shared read concurrency budgets (global slots, per-file
  permits, prefetch permits) used by the VFS read domain and direct reads
- `vfstypes` — shared types and path helpers
- `upload` — upload engine, persistent pending store (write-ahead journal),
  per-path scheduling, quiet-window checks, and upload admission
- `readcache` — durable read-chunk cache: index persistence (debounced via
  the injected `Debouncer`), async write queue, and the admission/replacement
  policy (`eviction.go`, which derives its budget tree from the index on each
  drain rather than maintaining byte counters); no other vfs-domain imports
- `delete` — delayed remote delete executor
- `read` — read domain (window/coalescing/chunk cache) and bounded
  read-event history
- `listing` — list domain (directory cache, prefetch, effective view)
- `mutation` — Rename/Mkdir/Remove coordinator use cases with per-use-case
  narrow interfaces
- `observe` — active-op tracking state (no Debug* query API)
- `faultinject` — cancel-injection rule registry (claim/release/fire state
  machine), control/test capability DTOs, plus the per-upload
  `Progress` applicator; fault-injection types are not re-exported by the
  `pkg/vfs` facade
- `diagnostics` — read-only DTOs and cross-domain aggregation (cache,
  staging, resolve/consistency, snapshot, health, read events, drivers), plus
  the capability interfaces consumed by control, CLI and test tools;
  diagnostics DTOs live in `pkg/vfs/diagnostics`
- `scheduler` — neutral real-time keyed scheduler shared by upload and
  delete; deterministic fake timers in tests

Capability contracts are enforced at compile time: `pkg/vfs` asserts the
full diagnostics surface on both `*VFS` and `*Namespace`
(`namespace_diagnostics_test.go`), and `pkg/vfs/drivecopy` asserts
`DriverCopySource` on `*Namespace`.

## Runtime Assembly

`pkg/core` is the reusable composition root:

1. Load config.
2. Build each concrete `drive.Driver` from the registered `pkg/drivers/*`
   packages.
3. Install driver state stores where supported.
4. Install bandwidth limiting into drivers that support it, then optionally wrap with `pkg/crypt`.
5. Build one `pkg/vfs.VFS` per configured mount.
6. Combine mounts into `pkg/vfs.Namespace`.
7. Expose filesystem and business operations to clients. `pkg/mobile` calls
   this Core API and adapts it for gomobile; desktop CLI/FUSE paths may also use
   the constructed `vfs.FileSystem` where appropriate.


### CLI Data Plane

`pkg/control` serves `/v1/fs/*` from the owner Core, and `pkg/fsclient` adapts
that endpoint back into a `vfs.FileSystem`. The wire contract between them is
specified in [Control Protocol](control-protocol.md). The read commands (`fs list`,
`fs stat`, `fs cat`, `fs find`, `fs du`, `fs df`, `fs pending`) and the write
commands (`fs put`, `fs mv`, `fs mkdir`, `fs rm`, `fs copy`, `fs get`,
`fs check`) connect through this client, so their reads and mutations land on
the same VFS, overlay and worker pool as FUSE and (later) the HTTP gateway.

Reads are streamed: `/v1/fs/read` copies the VFS reader straight to the response
body (with an optional `raw=1` for `fs cat --raw`), and `pkg/fsclient` exposes
the body as an `io.ReadCloser`, so `fs cat` never buffers the whole file.
`fsclient.FS` declares the optional capabilities it implements
(`raw_read`, `space`, `mount_space`, `upload_inspection`), which keeps
capability-gated commands such as `fs df`, `fs cat --raw` and `fs pending`
behaving as they do on a local VFS. Transport failures are mapped back to
`drive.ErrNotFound`/timeout errors so CLI messages stay comparable.

Mutations wait by path: `/v1/fs/wait` waits only for the pending uploads and
tasks of the requested path, so `fs put --wait-timeout` in a busy Core does not
time out because another client is still uploading. `fs copy` uses
`/v1/fs/copy`: the Core invokes the driver's direct copy so large trees are not
streamed through the CLI, then explicitly invalidates the affected listing
caches and recent-local-dir shadows (a driver-level copy bypasses the committer,
so nothing else would observe it). Background list fetches compare a mutation
generation before persisting, so a listing that raced a mutation is refetched
instead of cached.

Every mutating RPC carries an `X-Qrypt-Operation-Id` header. The CLI data plane
generates one per logical mutation and mostly retries verbatim; the control
server replays the recorded response for a repeated id within ten minutes, so a
transport retry cannot apply the same mkdir/remove/rename/copy twice. Direct
driver copies also publish `NotifyInvalidation` for the copied path and its
parent, so subscribed FUSE sessions drop their kernel attribute and directory
caches instead of waiting for the attribute/entry timeout (one second by
default) to expire.
`fs sync` also runs against the Core: every file operation goes through the
data plane, and the engine's wait-for-all-transfers callback calls
`/v1/fs/idle`, which blocks until the Core has no pending uploads or active
tasks (permanent upload failures surface immediately). `fsclient.FS.WaitIdle`
exposes that call; it is the only whole-filesystem settle primitive, so it is
reserved for commands with a global wait contract.

`internal/cli/fs/core_client.go` owns the connect-or-lazily-start helper. Every
`fs` command goes through the Core data plane; there is no in-process fallback
or environment switch left. `fs list --remote-names` and `fs copy --dry-run`
also run through the data plane (the resolve endpoint returns remote names and
dry-run only needs reads).

Journal maintenance commands (`fs journal replay/prune`) were removed: a
resident Core owns the upload journal in memory and rewrites it on flush, so
the CLI only inspects it (`fs journal`). Durable write-operation records live in
`<work_dir>/operations/<operation-id>.json`, written atomically (temp file,
fsync, rename, directory fsync) by the Core before and after each remote write.
Old binaries ignore that directory, so the records do not change the on-disk
format they read. `core ops reconcile` is served by the Core, reuses the same
postcondition classifier as startup recovery, and never performs a remote
write: it either settles a verified record, proves the call never started
(`intent` only), or leaves it `reconciliation_required`. `--forget` moves an
unresolvable record to the `abandoned` terminal state with an operator reason;
abandoned records stay visible and are excluded from automatic pruning.

Long operations (`fs rm -r`, `fs cp -r`, VFS↔VFS `fs sync`) have a third
persistent record: an operation handle under
`<work_dir>/operations-handles/<operation-id>.json`. The endpoint validates the
header id and fingerprint, writes the handle atomically, and only then submits
one or more tasks through the task manager; the handle stores `task_ids` plus
aggregated progress, and the task journal stays the execution truth. Completion
or cancellation folds the task outcomes into the handle (`succeeded`,
`partial_failed`, `failed`, `canceled`; `interrupted` when the task journal can
no longer prove what happened). Handles are retained for 7 days or the newest
10,000 terminal handles and are never auto-replayed; the three record kinds are
deliberately separate because they answer different questions (transport
idempotency for a single remote write, execution progress for a multi-task
operation, and per-task history).

### HTTP Gateway

`internal/httpapi` is the HTTP surface (read-only v1 plus v2 write endpoints).
It is a thin client of the resident Core: the gateway process obtains the
control endpoint and calls `/v1/control/status`, `/v1/fs/*` and
`/v1/control/mounts` through `pkg/control.Client`; the Core itself never listens
on TCP. `httpapi.NewClientCore` adapts a control client to the `Core` interface,
so production (`internal/cli/http`, which lazy-starts the Core with
`clicore.EnsureClient`) and tests share one implementation.

The handler tree enforces a bearer token (constant-time compare), a Host guard
against DNS rebinding, an Origin allowlist with CORS headers, and a global rate
limiter; per-stream concurrency is bounded for file reads. Responses use one
envelope (`{"data":...}` or `{"error":{code,message,retryable}}`).

Read endpoints (`/v1/fs/read`, `/v1/fs/download`, `/v1/fs/{list,stat}`,
`/v1/session`, `/v1/mounts`, `/v1/tasks`, `/v1/events`) keep the original v1
contract: `Range`/`If-Range`, `ETag`, `304` and `HEAD` sharing one `serveFile`
implementation.

v2 adds writes:

- `POST /v1/fs/upload?path=PATH[&offset=N][&wait=1]` streams the request body
  into `FSWriteAt` at `offset` (offset 0 calls `FSCreate` first; a resume calls
  `FSStat` to validate the target), flushes at the end, optionally waits for
  the path to settle with `FSWaitPath`, and reports the resulting offset and
  pending state.
- `GET /v1/fs/upload/status?path=PATH` reports the stored size and whether an
  upload for that path is still pending.
- `POST /v1/fs/{mkdir,remove,rename,copy,truncate}` accept JSON bodies and map
  to the same Core data-plane methods the CLI uses, so HTTP and CLI share one
  mutation and invalidation path.
- Low-level `create/write/flush` stay 405: clients must upload, which keeps the
  resumable, size-bounded path.
- Mutation context: `X-Qrypt-Operation-Id` is forwarded via
  `control.WithOperationID` so Core-side retry deduplication applies; requests
  that carry cookies must also send `X-Qrypt-CSRF-Token` equal to the bearer
  token (constant-time compare), while script clients using only
  `Authorization` are unaffected.

### Single Writer and Resident Core

A storage root (work dir) is owned by at most one runtime at a time. The
`pkg/core/ownerlock` package takes a `work_dir/owner.lock` advisory lock before
the VFS and its workers are built, and holds it until `Core.Close` has stopped
the workers and flushed caches. `pkg/core.BuildFileSystem` acquires it when
`Options.Owner` is set; `qrypt core serve` keeps the resulting Core resident and
exposes `GET /v1/control/status` / `POST /v1/control/shutdown` over the control
endpoint for `qrypt core status` and `qrypt core stop`.

Clients never attach blindly. `internal/cli/core.EnsureClient` compares the
Core's control `ProtocolVersion`, build version, config path and configuration
fingerprint from `GET /v1/control/status` before returning a data-plane client;
a mismatch tells the user to restart the Core instead of letting two builds or
two configurations write the same state.

Several runtimes in one process (for example a test helper or `Core.Reload`
opening a replacement before closing the old instance) share the same lease
through an in-process registry; the OS lock only excludes other processes.
Every `fs` command now goes through `internal/cli/core.EnsureClient` and the
Core data plane, so the only remaining in-process runtime owner is the
`qrypt core serve` process itself.
### Core-Hosted Mounts

FUSE sessions are hosted by the resident Core so every client shares one
filesystem instance, one set of caches and one mutation path. `pkg/core` does
not import `pkg/mount` (that would pull cgofuse into gomobile); it defines the
`MountHost`/`MountSession` interfaces in `pkg/core/mounts.go`, and
`internal/cli/core` injects a `pkg/mount` adapter when it starts the Core.
`Core.AttachMount` wraps the single namespace VFS in `pkg/vfs/subtree` so a
named mount (`view=/NAME`) and the namespace root (`view=/`) are projections of
the same filesystem rather than separate VFS instances. The mount manager keeps
a registry of hosted sessions, rejects duplicate mount points, removes entries
when a kernel-initiated unmount closes the session, and unmounts every FUSE
session in `Core.Close` before the VFS is closed. Control endpoints:
`GET/POST /v1/control/mounts` and `DELETE /v1/control/mounts/{id}`, served by
`qrypt mount` (attach client) and `qrypt unmount`.

This keeps construction policy out of VFS and keeps provider details out of the
mount layer.

The resident Core opens namespace mounts lazily (`core.Options.LazyMounts`):
`vfs.NewLazyNamespace` records every configured name for root listings and
mount health, but a driver's `Init` and root resolve happen on the first
operation that touches that mount, coalesced per mount. A cold `qrypt fs`
command therefore pays the startup cost of exactly the mount it uses, not of
every configured mount. eager construction remains the default for
`Core.BuildFileSystem` callers (mobile, tests, isolated mounts), and
`Core.Close` closes every mount opened lazily.

### Persisted Listing Cache

`pkg/vfs/listcache` persists each directory's raw remote listing as one JSON
file under `<work_dir>/cache/lists/<mount>/` (override:
`storage.list_cache_dir`). A file carries the mount, virtual path, an identity
fingerprint and the fetch time. The identity is derived by `pkg/core` from the
driver type, resolved backend root id, mount params, encryption config and
credential entry, so a listing written for another account/root/encoder is
discarded instead of served. Files are written atomically through a unique
temporary file and are pruned to `list_cache.max_size` (default 32 MiB per
mount) by mtime down to a low watermark.

Reads happen in `pkg/vfs/listing`: before `remote.Resolve` the lister asks the
cache for `parentPath`; a hit is projected through `View.ProjectChildren` (local
pending uploads, rename shadows and delayed deletes are always recomputed, never
persisted) and returns without any backend call. Misses fall through to the
existing resolve/list/commit path and, after a successful fetch, store the raw
remote list with the generation observed before the fetch.

Freshness is time-based: `list_cache.ttl` (default 30s, `"0"` disables, per-mount
override `[mounts.list_cache]`). `fs list --refresh` invalidates the listing via
the Core data plane (`/v1/fs/invalidate`, persisted file plus in-memory list
cache) before reading. There is no stale-on-error fallback: a listing that is
too old is refetched and its remote error is returned.

Invalidation is owned by the commit boundary. All listing-changing commits in
`pkg/vfs/view.Committer` (mkdir, remove, uploaded entry, dropped upload, remote
rename) report the affected directories; `pkg/vfs` deletes those persisted
files and advances an in-memory list generation. The generation is captured
before a fetch and re-checked in `Put`, so a fetch that raced a mutation is
never persisted (A-lists / B-renames / A-writes-old-list). The generation is
process-local on purpose: `Get` only checks TTL and identity, because the
single-writer owner lock guarantees no other process mutated the mount while a
previous owner's files were being written.

Observability: `debug collect`/`probe` snapshots embed a `list_cache` object
(hits/misses/puts/evictions/drops plus current bytes), and
`qrypt probe cache invalidate --path DIR` now drops a directory listing (a
directory path is no longer rejected). `qrypt probe cache clear` also clears the
list cache through `VFS.ClearReadCache`; `storage usage` reports
`list_cache_bytes`.

`internal/cli` and `pkg/mobile` import `pkg/drivers/all` for the full bundled
driver set.

## Drive Contracts

`pkg/drive.Driver` is the minimum read contract. Optional runtime behavior is
reported through `drive.Capabilities(driver)` and small focused interfaces:

- `Writer`
- `SourceUploader`
- `SpaceQuerier`
- `PathResolver`
- `Debugger`
- `RemoteNameResolver`
- `ForeignEntryLister`

Use `drive.HasCapability` before enabling optional behavior in higher layers.
Wrappers whose concrete method set is wider than their real runtime support
must implement `drive.CapabilityReporter`.

Upload sources may expose precomputed hashes through `drive.HashProvider`; this
is source metadata, not a driver capability.
Drivers that benefit from hashes before upload can declare the needed algorithms
with `drive.UploadHashRequirements`.

Drivers expose complete `drive.ReadPolicy` recommendations and optional
`ReadLimits`. Mount assembly creates one `ReadSource`, resolving the sparse
`[mounts.read]` override once and enforcing capability and hard-limit gates.
The same source serves VFS, streams, copies, share-fetch fallback, and edit
staging. Different mounts have independent runtimes; stable provider object IDs
key file admission inside each runtime. Renaming a path does not reset a budget.

`PlanResolver` evaluates initial, seek, and sequential policy before fetching.
The plan contains concrete foreground and lookahead windows, prefetch depth,
split shape, intent, cache admission, and worker count. Adaptive values and
configuration provenance never reach execution. A continuous FUSE read may use
bulk workers while keeping its original intent and cache writes. Every stream
refill resolves its current stage.

`ReadSource.Fetch` validates one bounded logical window. A fixed part size is a
ceiling, independent of the worker count; workers claim tasks lazily and write
disjoint spans of the output buffer. A copy advances through windows instead of
allocating a task/channel for every part in the file. Truncated windows do not
reach either the output stream or the cache. Range retries and strict-range
fallback live in `pkg/drive/fetch_range.go`, shared by all source consumers.

The source scheduler admits global and file capacity atomically. A waiting
foreground holds neither resource. Speculation reserves both without waiting;
it releases an unused reservation or runs exactly one charged request. A file
budget of one therefore permits idle lookahead without nested acquisition.
Window registration and removal compare load identity so late cleanup cannot
remove a replacement. Seek-sized reads avoid waiting for oversized lookahead;
a speculative wait has a bounded takeover interval.

### Abandoning a connection

Read fetches use explicit causes: caller cancellation, superseded lookahead,
network idle stall, total deadline, truncated body, or network failure. A local
bandwidth wait suspends the idle watchdog while remaining part of the total
budget. A total timeout alone is not evidence of a bad CDN edge. Quark penalizes
actual stalls and truncation, preserving healthy connections on caller cancel.
The debug trace separates admission queue, driver open, body, local wait, and
validation timing; driver open is not CDN TTFB or player first-frame latency.

### Shared credentials

One credential can serve several mounts of the same account. The config layer
merges `[[credentials]]` params into each mount before `drive.New`, while the
runtime layer keeps exactly one session per credential:

- `pkg/drive.CredentialSession` is the provider-neutral contract. The payload is
  opaque; the driver owns its schema (a cookie, an access/refresh token pair).
- `pkg/core/internal/credentials` implements the process-wide manager: one
  object per credential, versioned commits, subscriber fan-out, coalesced
  refresh, and an atomic session file under `state/credentials/<name>/`.
- `drive.CredentialSessionInstaller` is installed before `Init` for mounts that
  reference a credential. Drivers without it keep per-mount state.
- Credential param changes are detected through a params fingerprint, so every
  mount re-authenticates instead of reusing a session minted for the old
  credential.
- `state/driver/<mount>/` still owns mount-local state (upload sessions, offline
  layout); only the credential session is shared.

## VFS Responsibilities

`pkg/vfs` owns provider-independent filesystem semantics. Files are grouped
by domain. Cross-domain adapters expose only the view, driver, invalidation or
fault-injection seam needed by the receiving domain; they do not reconstruct
another domain's internal state.

- `vfs.go`: VFS construction, lifecycle, health, cache controls, shared path
  helpers, pending-upload lookup, and path locking. Upload state is owned by
  one `pkg/vfs/upload.Domain`, which contains the service/store, hash tracker, target
  index and engine; `debug` and `pathLocks` stay top-level because they are
  single-state and cross-domain.
- `driver_runtime.go`: driver capability checks and driver-backed backend
  factory for list, mutation, remote mutation, and debug driver exposure
- `listing.go`: public list operations, directory cache, list coalescing,
  directory prefetch, list backend around driver `List`, and list scheduler
  state
- `read.go`: public read operation and read-slot acquisition entrypoint
- `pkg/vfs/read/reader.go`: read window load/coalescing, bounded parallel
  sub-range fetch, read-window driver read, and the foreground fetch failure
  boundary (one idempotent retry after an idle timeout, up to three tries on a
  retryable provider status)
- `pkg/vfs/read/fetch_timeout.go`: resolved fetch bounds attached to the read
  context, plus foreground/prefetch timeout counters and the last timeout
  window exposed by the debug snapshot
- `pkg/vfs/read/stream.go`: bounded sequential stream and next-window prefetch
- `pkg/vfs/read/plan.go`: immutable `ReadPlan` and `PlanResolver`; explicit
  intent, access stage, max-stream hint, foreground and lookahead windows,
  prefetch-depth, and cache-write defaults.
  `pkg/core.buildMount` assembles a source using the driver policy and optional
  `[mounts.read]` override and passes it to the VFS and direct read
  paths; the mount debug snapshot exposes the effective profile and source.
- `pkg/readbudget/scheduler.go`: atomic admission implementation for global
  normal/high slots, per-file parallel permits, prefetch permits, and the
  foreground-read count
- `pkg/vfs/read/scope.go`: `ScopeRegistry`, the single owner of speculative
  prefetch lifetimes and cancellation reasons
- `pkg/vfs/read/cache_policy.go`: `CachePolicy` admission (hot vs durable) and
  the shared `lookupCachedChunk` path
- `pkg/vfs/read/helpers.go`: read intent/priority context, cache/window keys,
  and read debug helpers
- `pkg/vfs/read/state.go`: in-flight windows and read-domain state assembly
- `pkg/vfs/diagnostics/read.go`: bounded read-event summaries/details and the
  read intent/stream/cancel-reason projection
- `staging.go`: local write staging, create/write/flush/truncate/mtime
  operations, and write-side pending/staging/hash transitions
- `pkg/vfs/upload/domain.go`: the single upload owner assembled from service/store,
  hash tracker, target index and engine
- `upload.go`: VFS-facing upload methods, domain assembly, worker loop,
  snapshot hashing and read-cache seeding
- `pkg/vfs/upload/worker.go`: current-generation, quiet-window and admission
  checks behind `Service.ProcessPending`
- `pkg/vfs/upload/engine.go` and `commit.go`: one claimed generation's remote
  preparation, upload, replacement, failure recording, commit and rollback
- `upload_recovery.go`: persisted staging checks and pending-upload resume
  after restart; corrupt frozen generations remain available for recovery
- `upload_runtime.go`: view, observer, snapshot, fault and write-hash adapters
  at the upload domain's cross-domain seams
- `driver_runtime.go`: upload-side remote mutation adapter around
  driver calls used by the upload engine and upload replacement policy
- `pkg/vfs/upload/replace.go`: temporary upload naming and existing-file
  replacement
- `pkg/vfs/upload/service.go`: upload enqueue, quiet-window scheduling,
  cancellation, worker claims and concurrency admission
- `pkg/vfs/upload/store.go`: pending upload state, journal persistence and
  staging ownership
- `mutation.go`: public mutation operations, remote mkdir/list/rename/move
  backend, and local view/cache/pending-upload state boundaries for mkdir,
  rename, remove, and directory-copy flows
- `delete_executor.go`: delayed delete execution, remote delete runtime
  boundary, and delete scheduler state
- `delete_task.go`: delete task source boundary for deleted overlay records,
  restore, retry scheduling, and failure cleanup
- `visibility_overlay.go`: delete visibility, rename overlay, copy-hidden,
  unavailable filtering, and local child visibility state
- `resolve.go`: virtual path resolution against cached and remote entries,
  and the resolve-path cached-entry lookup / child commit boundary
- `view_state.go`: virtual view cache state, cached path rebase, list
  invalidation, local directory TTL, and local mtime overlays
- `stores.go`: read/upload store types and constructors
- `namespace.go`: multi-mount namespace contract (interfaces, errors,
  construction, lifecycle, path resolution)
- `namespace_read.go`, `namespace_write.go`, `namespace_task.go`,
  `namespace_query.go`: namespace route-by-operation (reads/cache control,
  writes/mutations, tasks, upload/space queries)
- `task.go`: VFS background task source integration for upload/delete tasks,
  including the upload task source boundary
- `debug.go`: debug schema types and debug process start time
- `debug_snapshot.go`: VFS and namespace snapshot aggregation, queue timers,
  overlay state, and read runtime counters
- `debug_active.go`: active debug operation state for begin, update, finish,
  and snapshot
- `debug_cache.go`: debug cache snapshot for read-cache and upload-journal
  state
- `debug_read.go`: debug read events for read sequence, cache counters,
  history append, history reads, and reset
- `debug_staging.go`: debug staging for pending uploads, active upload state,
  and local staging directory scans
- `debug_resolve.go`: debug resolve/consistency for pending lookup, cache IDs,
  driver diagnostics, remote names, and foreign entries
- `debug_health.go`: debug health for local health state and driver metric
  health merge
- `debug_upload.go`: debug upload active snapshot, history, progress, event,
  metadata, and extra-field state
- `debug_fault.go`: debug upload cancel fault injection for arm, clear, list,
  match, expiration, and fired marking
- `capability.go`, `diskfree.go`, `mount.go`, and `path.go`: capability
  reporting, disk space helpers, mount metadata, and path utilities
- `dir_prefetch_state.go`, `list_state.go`, `path_lock_state.go`, and
  `read_state.go`: small state containers for their domains
  health/driver listing

VFS also keeps mutable runtime state grouped by ownership instead of keeping
every mutex and map directly on `VFS`:

- `viewState`: cached virtual entries, directory list cache, locally created
  directory visibility, local mtime overlays, and delete/rename visibility
  overlays
- `deleteTaskState`: delayed delete timers, active remote deletes, and delete
  failures; it shares the delete overlay lock so visibility and execution state
  remain consistent
- `uploadScheduleState`: upload timers and delayed enqueue scheduling
- `uploadDebugState`: active upload snapshots and upload history
- `uploadFaultState`: debug upload cancellation fault injection state
- `uploadAdmission`: upload concurrency admission state
- `readHistoryState`: VFS read history and read operation sequence
- `activeDebugState`: currently active read/window/prefetch diagnostic
  operations
- `readSlotState`, `readWindowState`, `readFastPathState`, and
  `readPrefetchState`: read concurrency slots, in-flight read windows,
  hot-chunk/range-hit acceleration, and read prefetch tracking
  - `readFastPathState` groups `hotChunkState` for resident chunk data and
    `rangeHitState` for cached range promotion counters
- `dirPrefetchState`: directory prefetch in-flight/cooldown state and
  background context
- `listState`: in-flight directory list coalescing
- `pathLockState`: per-path serialization for staging mutation, truncate, and
  generation rotation

The grouping is an internal maintenance boundary, not a public extension API.
Callers should still use `vfs.FileSystem`, `vfs.Namespace`, or `pkg/core`.
Tests should prefer constructing VFS through `New` unless they intentionally
exercise a small internal helper with explicit state initialization.

`vfs.FileSystem` is the file-operation contract. Upload internals such as
`PendingUpload` are exposed through the narrower `UploadInspector` diagnostic
interface, not as part of the base filesystem contract. VFS and Namespace also
implement `task.Source`, so core task management can consume upload/delete
background tasks without a legacy adapter layer.

VFS should not know provider API details. It should operate on `drive.Entry`
and optional `drive` capabilities only.

### Read fetch timeouts

Reads have two lifetimes: cancellation ("the caller no longer needs the data")
and a failure boundary ("the provider will not deliver"). The read layer owns
the failure boundary; it must not depend on the FUSE caller passing a context
with a deadline.

- Each window fetch derives a context with the profile's `FetchTotalTimeout`,
  and `pkg/drive.ReadBodyLimited` aborts the body when it produces no bytes for
  `FetchIdleTimeout`. The idle bound is the primary stall detector; a slow but
  moving provider keeps resetting it.
- `pkg/drive/fetch_timeout.go` classifies both bounds as
  `drive.FetchTimeoutError`, which unwraps to `context.DeadlineExceeded` so
  `drive.ErrorCategory` reports `timeout` and FUSE maps the read to `EIO`.
- A timed-out foreground window retries the Range GET once before failing the
  whole window; partial data is never mixed into the result. One deadline
  covers both attempts.
- A Range GET that fails with a retryable status is replayed instead of failing
  the read: `5xx`, `408`, and `429` (the last reaches the read layer as
  `drive.ErrRateLimit`) get up to three total tries with a 200/400 ms backoff.
  The backoff is charged to the same fetch deadline, so a slow request plus the
  wait can never outlive the range budget. Statuses with a stable sentinel
  (`drive.ErrAuth`, `ErrPermission`, `ErrNotFound`, `ErrConflict`,
  `ErrInvalidInput`) and `drive.ErrUnsupported` still fail on the first
  attempt; a persistent 5xx exhausts the three tries and surfaces the provider
  error, not a timeout.
- A local bandwidth limit is not provider silence. The bandwidth limiter's
  token wait happens *inside* the body read while the provider has already
  answered, so the idle bound would otherwise abort a healthy fetch: at the
  default 30 s idle a 64 KiB body read throttled below about 2 KiB/s would pass
  the bound, and contended shared limits can reach it too. The read paths mark
  the fetch context with `drive.WithLocalWaitTracking`, the limiter reports its
  waits, and the watchdog keeps waiting while one is active. The total bound
  still applies, so a limit too low to finish a window in time still fails.
- A timed-out prefetch is a silent cancellation: it records
  `prefetch_cancel_reason=timeout`, releases its prefetch permit and window
  entry, and never fails a caller read. A foreground read that was waiting on
  that window takes the load over.
- `ReadStream`, `drivecopy`, and direct-part reads use the same bounds
  (`drive.ReadSource`), and drivers bound the response-header
  phase through their HTTP transport.
- Read events carry `cancel_reason=timeout`, `wait_us`, and `fetch_us`; a
  replayed range reports `fetch_attempts` and the last `fetch_retry_reason`
  (`timeout`, `truncated_body`, `status_5xx`, `rate_limited`,
  `request_timeout`). The mount debug
  snapshot exposes `read_timeouts`, `prefetch_timeouts`, and `last_timeout`,
  plus lookahead accounting: `deduped_lookahead_chunks` counts lookahead chunks
  the scheduler skipped because an in-flight window already covers them, and
  `overlapping_window_chunks` counts chunks a newly admitted window shared with
  one already in flight. The dedupe should keep the latter at zero; a nonzero
  value means duplicate provider work. Window shape counters split by intent
  (`interactive_window_loads`/`interactive_window_chunks` and
  `bulk_window_loads`/`bulk_window_chunks`) show what shape playback and
  downloads actually admitted; read events are rate limited, so a download's
  window shape would otherwise not appear in the log at all. The resolved read
  policy in the same snapshot carries `warnings` for shapes that cannot execute
  as written (bulk streams or lookahead depth above `max_in_flight`, a minimum
  parallel size wider than the bulk window).

## Upload State Flow

A pending upload moves through stages owned by `pkg/vfs/upload.Domain`. The journal is
the source of truth; schedules and worker claims are disposable runtime
indexes over it:

1. **Staging** (`staging.go`): `WriteAt`/`Flush` write
   the local staging file and update the `PendingUpload` record and matching
   incremental hash state. The record holds the staging reference.
2. **Schedule** (`pkg/vfs/upload/service.go`): `EnqueueAfter` replaces the
   path's deadline in the journal-backed minimum-heap index. It does not move
   pending content into a production channel or create a timer per file.
3. **Worker** (`upload.go`, `pkg/vfs/upload/worker.go`): `Service.Receive`
   claims an eligible path, reloads its current journal record, and
   `ProcessPending` applies current-generation, quiet-window and admission
   checks before calling the engine.
4. **Engine - claim/snapshot** (`pkg/vfs/upload/engine.go`, `upload.go`): the
   engine atomically marks the generation claimed before
   `freezeSnapshot` syncs/stats/hashes the staging file into an
   `uploadSnapshot`, then rechecks the pending record. Ownership: the
   snapshot freezes staging contents; the record must still be the latest
   for the path or the upload is skipped (removed/superseded).
5. **Engine - remote** (`pkg/vfs/upload/engine.go`): target preparation decides
   replace semantics, then `PutSource` streams the snapshot. Failures are
   recorded via `recordFailure` (permanent vs retryable) and the record
   decides requeue.
6. **Replace** (`pkg/vfs/upload/replace.go`): `replaceUploadedFile` applies an
   existing-file replacement under the final name.
7. **Commit/Cleanup** (`pkg/vfs/upload/commit.go`): `finalizeUpload` seeds the
   read cache, commits the entry into the effective view, removes the pending
   record (`RemoveIfUnchanged` - a moved-on record rolls the upload back
   via `rollbackUploadedEntry`), then removes the staging file.

The transfer of ownership is checked at each handoff: the record must be
unchanged (same generation) or the upload is superseded and rolled back;
staging is only removed once the record is gone; the uploaded entry is only
committed after the record confirms it.

## Upload Responsibilities

`pkg/core.UploadService` is the business-level upload boundary for clients,
mobile bindings, CLI flows, and directory watchers. It owns default destination
resolution, default upload directory creation, conflict policy, remote
completion confirmation, and cache refresh after successful upload.

Destination resolution is isolated in `UploadDestinationResolver`. It maps empty
or relative upload destinations to `[upload].default_mount/default_path` and
returns the default directory that UploadService should create before uploading.

UploadService writes through `UploadBackend`. The default `VFSUploadBackend`
wraps the internal `vfs.FileSystem` API so it can reuse staging, retry,
instant-upload hashes, and driver capabilities. Direct upload stream tasks use
the VFS `SourceUploader` fast path when the destination driver can stream a
`drive.ReadOnlyFileSource`; otherwise they can still fall back to staging.

UploadService is not a FUSE entry point: clients should not copy files into a
mounted qrypt directory to create upload tasks. FUSE and upload tasks share
VFS/driver state but remain separate protocol adapters.

## Mount Responsibilities

`pkg/mount` translates FUSE callbacks into `vfs.FileSystem` calls and
contains platform mount/unmount behavior. FUSE operation files are grouped by
behavior:

- `adapter_fuse.go`: common attribute/access operations
- `adapter_fuse_dir.go`: directory operations
- `adapter_fuse_file.go`: file open/read/write/truncate operations
- `adapter_fuse_mutation.go`: unlink/rmdir/rename operations
- `adapter_fuse_metadata.go`: chmod/chown/time/statfs operations
- `adapter_fuse_xattr.go`: extended attributes

Platform-specific FUSE mount attributes are configured under `[mount.options]`
and passed through by `pkg/mount`; the callback adapter does not emulate
Apple-specific metadata policy.

Mount code should not implement cloud-drive semantics. It should convert FUSE
inputs and errors, track handles, and delegate behavior to VFS.

## Extension Rules

- Add a new provider under `pkg/drivers/<name>`.
- Register it through `drive.Register`.
- Add it to `pkg/drivers/all` when it should be bundled by qrypt clients.
- Keep provider parameters under `[[mounts]].params`.
- Use `drive.Capabilities` in diagnostics and contract tests.
- Preserve optional capabilities when adding wrappers.
- Add provider behavior tests with fake clients or fake servers; do not require
  real accounts for unit tests.
- Prefer adding VFS behavior in the responsibility file that owns that behavior,
  not in a generic catch-all file.

## Complexity Guardrails

These rules keep the codebase from growing unbounded complexity; they apply to
all new code:

- New logic goes behind the caller's own narrow interface first; do not widen
  a package API to satisfy one caller.
- A new public API needs at least two real call sites before it is exported,
  unless an exported method is necessary for a narrow cross-package boundary;
  do not add a second call site solely to satisfy this rule.
- A new state field must document its owner and lock discipline.
- Every concurrency bug fix ships with a regression test.
- Split a large file's existing responsibilities before adding new code to it.
- Benchmarks are diagnostics only; keep them out of the business state machine.
- `context.Background()` is allowed only for process-level initialization and
  root lifecycle contexts. API calls, background tasks and shutdown paths
  derive from the owning context (mobile sessions keep a lifecycle context
  canceled at close; VFS background deletes use the VFS lifecycle context);
  shutdown uses a bounded timeout instead of a bare background.

## Verification

Before merging architectural changes, run:

```sh
go test ./...
git diff --check
```

For driver changes, also verify `docs/for-developer/driver-development.md` and
add capability or CRUD contract coverage when the driver supports writes,
uploads, or debug snapshots. Use CRUD tests for explicit active driver probing;
runtime mount health is derived from recent VFS operations.
