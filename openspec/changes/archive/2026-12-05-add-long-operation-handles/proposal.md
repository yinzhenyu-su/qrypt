## Why

Recursive remove, recursive copy, cross-mount move and `fs sync` are long operations, but today a client can only block on the request, time out, or watch the internal task journal. The control protocol has no client-facing handle: nothing names the operation, exposes progress, or lets another client query or cancel it. The task journal already executes and persists most of this work, and `docs/for-developer/control-protocol.md` already lists async operation handles as a P1 target, so the missing piece is a thin operation envelope over the existing executor.

## What Changes

- Add a durable operation envelope: `POST /v1/fs/remove?async=true` and `POST /v1/fs/copy?async=true` return `202 {"operation_id", "state"}`; `GET /v1/control/operations/{id}`, `GET /v1/control/operations?state=&limit=`, `POST /v1/control/operations/{id}/cancel` and `GET /v1/control/operations/{id}/wait?timeout=` expose it.
- The envelope is persisted in `<state dir>/operations-handles/<id>.json` with atomic writes (temp file + fsync + rename + directory fsync). It carries the request fingerprint, kind, state (`queued`, `running`, `canceling`, `succeeded`, `partial_failed`, `failed`, `canceled`, `interrupted`), aggregated progress, execution task IDs, result summary and error.
- Execution reuses the existing task manager: recursive remove becomes a `delete_batch` task, recursive copy a `copy`/`move_batch` task. The handle stores the task IDs and aggregates their progress, so recovery, retry and partial results keep working.
- Idempotency: a retry with the same `X-Qrypt-Operation-Id` and request fingerprint returns the same handle; a different fingerprint returns `409 operation_conflict`; the idempotency window equals the retention period.
- Cancel stops pending work and interrupts in-flight work. Already-applied remote effects are **not** rolled back; a canceled operation MUST report its partial per-item outcome. A cancel that arrives before the operation becomes terminal moves it to `canceling`.
- Retention: terminal handles are pruned after 7 days or when more than 10,000 exist; non-terminal and `interrupted` handles are never auto-pruned. The result stores a summary and task IDs, not full item details; once task details are gone the handle reports `details_expired: true`.
- Slice 2 makes `fs sync` a Core-executed long operation with the same envelope (`POST /v1/control/sync`), reusing `pkg/syncer` plans, sessions and the session file lock. The first slice supports VFS-to-VFS sync; a local-directory side stays CLI-executed and is out of scope until the Core local-path trust decision is made.
- CLI: `fs rm -r` / `fs cp -r` gain `--detach`; by default they still wait for the terminal state and print the same result. `fs sync` keeps its summary, exit codes and `--dry-run` output, adds `--detach`.
- Additive protocol surface in v2: capabilities gain `fs.operations` and `fs.operations.stream` (and `fs.sync.operation` in Slice 2). No protocol version bump; old clients ignore the new feature flags and endpoints.
- Fix the stale client recipe in `docs/for-developer/control-protocol.md` that still describes `PUT` chunk uploads and `/v1/fs/upload/{id}`.

Not in scope: recursive delete/copy atomicity, rollback of applied effects, operation handles for reads, local-directory sync in Core, and a generic batch API.

## Capabilities

### New Capabilities

- `operation-handles`: the client-facing long-operation envelope — async entry points, query/list/wait/cancel, progress and partial outcomes, retention and idempotency, restart recovery, and event streaming keyed by operation ID.

### Modified Capabilities

- `durable-write-operations`: asynchronous long operations also carry a stable operation ID, but their durable record is the operation handle and their per-item effects are covered by the execution task's item journal; success may only be reported after the terminal state.

## Impact

- `pkg/control`: handle model/store, async dispatch for remove/copy, operations endpoints, client methods, capability features.
- `pkg/core`: runner wiring to the task manager, restart recovery of non-terminal handles, Core-executed sync service in Slice 2.
- `pkg/task`: read/subscribe only; no lifecycle or type changes.
- `internal/cli/fs`: `--detach` and wait paths for `rm -r`, `cp -r`, `sync`, while preserving existing output and exit codes.
- `internal/httpapi`: optional pass-through of async remove/copy for gateway clients.
- Docs: `docs/for-developer/control-protocol.md` (new endpoints, recipe fix), `docs/for-user/cli.md`, `docs/for-developer/architecture.md`; i18n catalogs for new flags/help.
- Tests: handle store atomicity/retention, async remove/copy happy path, same-ID replay and fingerprint conflict, cancel with partial outcome, restart interrupted recovery, wait timeout, Slice 2 sync progress/cancel/resume, CLI integration.
