## Context

See `proposal.md` for motivation. The relevant current state:

- `pkg/control/operation_store.go` already stores one durable record per single write attempt under `<state dir>/operations/`, with atomic writes, stable IDs (`X-Qrypt-Operation-Id`) and fingerprint conflict handling. Long operations are a different record type and must not be mixed into that directory, because `core ops list/show/reconcile` iterate it and interpret its states.
- `pkg/task` already executes destructive batches (`delete_batch`, `copy`, `move_batch`) with durable item journal, retry, cancel, partial-failure and core-level startup recovery. `pkg/core/delete_task.go` (`createDeleteTask`), `pkg/core/copy.go` (`createCopyTask`) and `pkg/core/move.go` (`createMoveTask`) are the existing submission paths; `task.Manager` is created by `Core.newTaskManager`, and `Core` is already injected into `CommandServer` as `TaskJournal`.
- `coreFSService.Remove` and the recursive branch of `coreFSService.Copy` are synchronous today. `fs sync` runs in the CLI process on top of `pkg/syncer`, which already persists a resumable session (`pkg/syncer/session.go`: `Session`, `PersistRoot`, `SessionKey`, `state.jsonl`) behind a file lock.
- `pkg/control/command.go` owns the command mux; services are attached via setters (`SetFSService`, `SetTaskJournal`, ...). `docs/for-developer/control-protocol.md` already sketches `202 {"operation_id"}` plus `GET /v1/control/operations/{id}` and cancel as the P1 shape.

## Goals / Non-Goals

**Goals:**

- One client-facing envelope for long destructive operations that any client can query, wait on, cancel and observe through events, while the actual work stays in the task subsystem.
- A persisted handle that becomes terminal exactly once and agrees with the task journal across Core restarts.
- Keep the existing synchronous single-write durability path untouched for non-recursive operations.
- Keep `fs rm -r`, `fs cp -r` and `fs sync` externally compatible (same output and exit codes) while adding `--detach`.

**Non-Goals:**

- Atomicity or rollback for recursive batches; cancellation keeps applied effects.
- Operation handles for reads/downloads (they already have task-based observation).
- Core-executed sync with a local directory side in this change.
- Changing task lifecycle, task types or item semantics.
- A generic client batch API beyond remove/copy/sync.

## Decisions

### D1. Handle record and storage are separate from write-operation records

New record type `OperationHandle` (schema 1) stored at `<state dir>/operations-handles/<operation-id>.json`:

- `operation_id`, `kind` (`remove`, `copy`, `move`, `sync`), `fingerprint`, `request` (kind-specific JSON, capped at 1 MiB, no credentials/content), `state`, `created_at`, `started_at`, `updated_at`, `finished_at`, `progress`, `task_ids`, `session_key`, `result`, `error`.
- States: `queued`, `running`, `canceling`, `succeeded`, `partial_failed`, `failed`, `canceled`, `interrupted`.
- Writes reuse the same atomic discipline as `operation_store.go`: temp file `0600`, `fsync`, `rename`, directory `fsync`. IDs share the existing validation rule.
- Alternatives: extending `operation_store` with a kind column. Rejected: its `List`/`Pending`/`Reconcile` semantics assume single-attempt intent/result, and mixing would make `core ops` and reconciliation read records they cannot classify. Separate directory keeps both contracts explicit.

### D2. The envelope maps to task IDs; the task journal remains the execution truth

A handle stores 1..N task IDs. Most batches create exactly one batch task (`delete_batch`, `copy`, `move_batch`); the handle aggregates its `Progress` and terminal item outcomes. The handle never duplicates per-item state: item detail stays in the task journal and the handle keeps only counts and a summary.

A thin `OperationHandleService` interface is added to `CommandServer` (`SetOperationHandleService`), implemented by `*Core`:

- `Start(ctx, handle) (taskIDs []string, err error)` submits work through the existing `createDeleteTask`/`createCopyTask`/`createMoveTask` paths and returns the task IDs. It MUST NOT start remote work before the handle record is durably written.
- `Cancel(ctx, handle)` cancels the linked tasks (or the runner context for sync).
- `Recover(ctx)` is called from `Core.StartControlServer` after the store opens.

The service subscribes to `task.Manager` updates (`Subscribe`/`SubscribeFrom` per task ID) to refresh progress and terminal state. Query paths read the persisted handle and may refresh from the task journal if the handle is stale, so a missed subscription cannot leave a running handle stuck.

Alternatives: putting the handle inside the task record. Rejected: tasks describe execution units, a handle may aggregate several, and task dismiss/retention is a user-facing UI concern that must not decide API retention.

### D3. Async entry points are recursive remove/copy only in Slice 1

- `POST /v1/fs/remove?async=true` and `POST /v1/fs/copy?async=true` accept async only when `recursive=true`; otherwise the server returns `400 async_requires_recursive` and keeps the synchronous durable path.
- The async path generates or accepts `X-Qrypt-Operation-Id`, persists the handle as `queued`, returns `202 {operation_id, state}`, and starts execution in a Core-lifetime goroutine. A submit failure turns the handle into `failed` with a stable code; it is never reported as success.
- Same ID + same fingerprint returns the existing handle (`202` if non-terminal, `200` if terminal, `replayed=true`); different fingerprint returns `409 operation_conflict`.
- Slice 2 adds `POST /v1/control/sync`, which is always async (unless `dry_run=true`).

### D4. Query, list, wait and cancel shapes

- `GET /v1/control/operations/{id}` returns the handle snapshot plus `details_expired` when task details are gone.
- `GET /v1/control/operations?state=&limit=` lists handles newest first, `limit` default 50, max 500; states accept the canonical names plus `pending` as an alias for non-terminal.
- `GET /v1/control/operations/{id}/wait?timeout=30s` long-polls until terminal or timeout (cap 5 minutes). Timeout returns `200` with `timed_out=true` and `state`; it never cancels the operation. Wait is a convenience over the same snapshot, not a second source of truth.
- `POST /v1/control/operations/{id}/cancel` is idempotent: non-terminal → `canceling`, then `canceled` after tasks converge; terminal → current terminal state, unchanged. Cancel is asynchronous by design and returns the handle immediately.
- Route registration keeps literal paths (`/v1/control/operations`, `/v1/control/operations/`) ahead of ID prefixes, matching the lesson from `/v1/operations/reconcile`.

### D5. Progress aggregation and terminal mapping

- Items: `items_total` is the sum of task item totals once expanded, `items_done` counts terminal items, `items_failed` counts failed items, `bytes_done/bytes_total` sum task byte progress, `current_path`/`phase` come from the first running task.
- Terminal mapping: all tasks succeeded → `succeeded`; any failed item or task `partial_failed` → `partial_failed`; all tasks canceled → `canceled`; a task `failed` with no successful items → `failed`. The handle MUST report `partial_failed`, never `succeeded`, when any item failed.
- A handle with no task IDs after a crash is `interrupted`, not `failed`, because the work may have partially happened through a lost submission.

### D6. Cancellation stops work without rollback

Cancel flips the handle to `canceling`, cancels linked tasks via `manager.CancelTask`, and lets the task journal reduce in-flight items. Terminal aggregation counts applied items as succeeded and reports not-started items as canceled. Already-applied remote effects are never undone. Duplicate cancel and cancel-after-terminal are no-ops on the result.

### D7. Restart recovery agrees with the task journal

On `Core.StartControlServer` (after the store opens) and after each mount/service attach:

1. Load non-terminal handles.
2. If `task_ids` is non-empty: refresh from the task journal. All terminal → aggregate terminal result. Any running/queued → keep `running` and re-subscribe. No matching tasks and store is healthy → `interrupted`.
3. If `task_ids` is empty (crash between handle write and task submit): `interrupted`; never auto-replay. The client may cancel or an operator settles it explicitly.
4. Corrupt individual handle files are quarantined and surfaced through `core status`/logs instead of failing Core startup; a store-level open failure is fatal, matching `operation_store`.

Recovery is idempotent: running it twice yields the same state and issues no remote writes.

### D8. Retention and idempotency window

- Prune terminal handles older than 7 days or beyond the newest 10,000 terminal records, whichever triggers; prune on store open and after terminal updates.
- Never prune `queued`, `running`, `canceling` or `interrupted`.
- The idempotency window equals retention; after pruning, the same operation ID starts a new operation. This is documented and exposed in `control-protocol.md`.
- Task-center dismiss/cleanup does not touch handles; the handle keeps the summary and reports `details_expired=true`.

### D9. Events are snapshots with a monotonic revision

`GET /v1/control/events?operation=<id>&after=<seq>` streams JSON events. The handle's `updated_at`-ordered revision counter is the sequence: each update increments it, and an event carries the full snapshot plus `seq`. A client reconnecting with `after=n` receives the current snapshot immediately if its `seq > n`, so a terminal event is never lost while the handle is retained. The stream is implemented by polling the handle store at a bounded interval (250 ms) with a per-connection revision guard; no separate event log is added. The GET snapshot remains the authoritative source.

Alternative: reuse the task event subscription directly. Rejected: task events are per execution unit, do not exist for Core-executed sync, and would expose task internals the handle is meant to hide.

### D10. Slice 2 executes sync inside the Core and reuses the syncer session

- `POST /v1/control/sync` accepts source, destination and the existing sync flags. Both sides MUST resolve to virtual paths inside configured mounts; any local-directory side returns `400 sync_requires_virtual_paths` and no handle is created. `dry_run=true` returns the plan synchronously (`200`) and creates neither handle nor writes.
- Execution reuses `pkg/syncer` plan/execute with the persisted `Session` under `PersistRoot()`, protected by the existing session file lock; the handle stores the session key.
- Progress comes from the syncer's per-file callbacks mapped into the same progress fields; cancel cancels the runner context and lets the current file finish or abort per syncer semantics, then reports applied/未完成 counts.
- Restart: the handle stays `running` while the session can resume; a session that cannot be read gives `interrupted`. Resuming reuses `Session` state so completed files are not rewritten.
- CLI: `fs sync` keeps local-side execution when a local path is involved; for VFS↔VFS it calls the Core operation, waits by default, prints the existing summary and returns the existing exit codes; `--detach` prints the operation ID.
- The runner deliberately streams through a VFS view that exposes only `vfs.Reader`/`Writer`/`UploadWriter`/`ModTimeWriter`/`WaitUploadsIdle`, hiding `diagnostics.DriverCopySource`. During implementation, server-side copy inside the Core reported success (`Pass:true`) while the destination listing stayed empty because it bypassed the VFS upload session (localfs `server_side_copy` was a no-op for this path). Until per-driver server-side sync is proven end to end, sync keeps the same streaming path as every other VFS write.
- Enabling this required `pkg/core` to import `pkg/syncer` (composition, no cycle: syncer → vfs/drive). `scripts/ci/checkarch/main.go` and `docs/for-developer/package-boundaries.md` were updated to declare that dependency; the alternative (injecting a runner from `internal/cli`) would have hidden the runner from `pkg/core` tests and left `qrypt core serve` dependent on a CLI-supplied adapter.

### D11. Protocol compatibility

The surface is additive on protocol v2: new endpoints and capability features `fs.operations`, `fs.operations.stream` (and `fs.sync.operation` in Slice 2). Old clients ignore the feature flags. A v1 client is already refused by the existing handshake. Handles live only in Core state; older binaries ignore `operations-handles/`, so rollback leaves no dangling remote work once tasks finish.

## Risks / Trade-offs

- [Handle written but task submission never happens] → `interrupted` after restart, no auto-replay; visible and cancellable, consistent with the "no blind retry" rule.
- [Handle terminal but task journal write lost] → terminal aggregation re-derives from the task journal; a handle is never flipped to success without observable task results.
- [Double execution on retry] → same-ID retry returns the stored handle and never re-submits; the runner is only started by the request path that created the handle.
- [Long-poll and event polling add load to Core] → waits and event streams use bounded intervals and per-connection goroutines; caps documented (wait ≤ 5 min, stream read timeout 60 s).
- [Handle store grows unbounded] → 7-day/10,000-terminal retention; non-terminal records are intentionally unbounded but bounded in practice by Core restarts and client retries.
- [Sync moved into Core lengthens the Core request surface] → Slice 2 is gated on Slice 1 acceptance; VFS↔VFS only, local-side trust decision deferred; CLI falls back to its current executor when a local path is involved.
- [Task-center dismiss during handle lifetime] → handle summary survives; `details_expired=true` instead of fabricated detail.
- [SSE/event snapshot polling could miss intermediate states] → events are documented as progress hints; GET snapshot is authoritative; terminal state is always observable.

## Migration Plan

1. Slice 1: additive endpoints, CLI detach flags, no storage format change. Deploy Core first, clients later; old clients never call async paths.
2. Slice 2: switch VFS↔VFS `fs sync` to the Core operation behind the `fs.sync.operation` capability; keep the CLI executor as fallback when the Core lacks the feature or a local path is involved.
3. Rollback: stop using async entry points; pending handles show `interrupted` and are visible/cancellable; no data migration is needed. Delete `operations-handles/` only after confirming no non-terminal handles.

## Open Questions

- Should a later slice support `async=true` for single-file remove/copy (uniform entry) in addition to recursive batches?
- Should the wait endpoint also accept a caller-provided idempotent "wait token" for HTTP intermediaries, or stay a simple long-poll?
- Should `core status` surface a count of non-terminal handles as it does for pending write operations, or is `GET /v1/control/operations?state=pending` enough for now?
