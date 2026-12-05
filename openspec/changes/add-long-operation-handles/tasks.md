## 1. Operation handle store and model

- [x] 1.1 Add the `OperationHandle` model and an atomic file store under `<state dir>/operations-handles/` (temp file `0600` + fsync + rename + directory fsync), with `Open`, `Load`, `Create`, `Update`, `List` and ID/fingerprint validation; verify with store tests covering round-trip, atomic replace, malformed record rejection and `go vet ./pkg/control/`.
- [x] 1.2 Implement terminal retention (7 days or newest 10,000 terminal handles, never pruning queued/running/canceling/interrupted) and cleanup on open/terminal update; verify a test that seeds old and excess terminal records plus non-terminal records and asserts only terminal ones are pruned.
- [x] 1.3 Implement same-ID replay and fingerprint conflict semantics (`202` non-terminal, `200` terminal with `replayed=true`, `409 operation_conflict` for a different fingerprint) and the documented idempotency window; verify unit tests for all three paths.
- [x] 1.4 Quarantine corrupt individual handle files while failing startup only on store-level errors; verify a test that a corrupt record is skipped and surfaced while valid records still load.

## 2. Core runner and async dispatch

- [x] 2.1 Add the `OperationHandleService` interface to `pkg/control` and wire `SetOperationHandleService` from `Core.StartControlServer`, including opening the store and running recovery; verify `go build ./pkg/control/ ./pkg/core/` and a test that the service is attached.
- [x] 2.2 Implement async recursive remove: `POST /v1/fs/remove?async=true` persists a handle, submits `delete_batch` through the existing `createDeleteTask` path and returns `202`; reject async without `recursive=true` with `400 async_requires_recursive`; verify handler tests for 202, the 400 path and "no task started before the handle is persisted" using a crash-point test.
- [x] 2.3 Implement async recursive copy likewise through `createCopyTask` (and `move_batch` for cross-mount move if represented as a move), returning the same handle shape; verify handler tests for 202, replay and submit-failure → `failed`.
- [x] 2.4 Aggregate task progress and map terminal task outcomes to `succeeded` / `partial_failed` / `failed` / `canceled`, including `items_*`, bytes, `current_path` and `phase`; verify tests with mixed item outcomes asserting `partial_failed` is never reported as `succeeded`.
- [x] 2.5 Implement cancel: `canceling` → task cancellation → `canceled`, idempotent, no rollback, partial counts in the result; verify tests for cancel while running, repeated cancel and cancel-after-terminal.
- [x] 2.6 Implement restart recovery that refreshes non-terminal handles from the task journal: terminal tasks → terminal handle, recoverable tasks → `running` and re-subscribe, missing tasks/empty `task_ids` → `interrupted` with no replay; verify tests that simulate each branch and assert recovery is idempotent.

## 3. Query, wait, cancel and events endpoints

- [x] 3.1 Add `GET /v1/control/operations/{id}` and `GET /v1/control/operations?state=&limit=` with `pending` alias, bounded limit and route ordering ahead of ID prefixes; verify handler tests for snapshot fields, not-found, list filtering and route precedence.
- [x] 3.2 Add `GET /v1/control/operations/{id}/wait?timeout=` with a 5-minute cap, returning `timed_out=true` without canceling; verify tests for immediate terminal return, timeout while running, and continued progress after timeout.
- [x] 3.3 Add `POST /v1/control/operations/{id}/cancel` as a thin wrapper over the runner cancel with idempotent semantics; verify handler tests for non-terminal, duplicate and terminal cases.
- [x] 3.4 Add `GET /v1/control/events?operation=<id>&after=<seq>` streaming snapshots with a monotonic `seq` and reconnect behavior; verify tests for monotonic sequence, terminal event after reconnect and that GET remains authoritative when the stream is unavailable.
- [x] 3.5 Add `control.Client` methods for create-async remove/copy, get, list, wait, cancel and stream subscription; verify client tests against an httptest command server.
- [x] 3.6 Advertise `fs.operations` and `fs.operations.stream` in capabilities, keep protocol v2 and reject v1 clients unchanged; verify capability tests and the surface test asserting `fs.write` stays gone.

## 4. CLI detach and wait paths

- [x] 4.1 Wire `fs rm -r` to the async entry point with a `--detach` flag: default waits and prints the existing summary/exit codes, detached prints the operation ID; verify CLI tests for both modes.
- [x] 4.2 Wire `fs cp -r` the same way, including replay of a terminal handle and cancel-free default behavior; verify CLI tests.
- [x] 4.3 Add shared CLI helpers for waiting on a handle (bounded timeout, progress hint, timeout message) and JSON output; verify unit tests for terminal/timeout/failed formatting.
- [x] 4.4 Add i18n keys for the new flags/help/messages and regenerate the catalog; verify `python3 scripts/schema/check-cli-i18n.py` reports the catalog as complete.

## 5. Slice 2: Core-executed sync as a long operation

- [x] 5.1 Implement the Core sync runner for VFS-to-VFS sync on top of `pkg/syncer` plans with the persisted `Session` and file lock, reporting per-file progress and cancellable contexts; verify runner tests with a fake/local VFS covering progress, cancel and resume.
- [x] 5.2 Add `POST /v1/control/sync` returning the same handle shape, `400 sync_requires_virtual_paths` when any side is local, synchronous `dry_run` plan output without a handle, and restart recovery (`running` while resumable, otherwise `interrupted`); verify handler and recovery tests.
- [x] 5.3 Switch CLI `fs sync` to the Core operation for VFS↔VFS, keep the CLI executor when a local path is involved, preserve summary/exit codes and `--dry-run` output, add `--detach`; verify CLI tests for both backends.
- [x] 5.4 Advertise `fs.sync.operation` and verify the capability test plus the fallback when the Core lacks the feature.

## 6. Documentation, integration verification and acceptance

- [x] 6.1 Add integration tests that start an in-process Core and cover async recursive remove/copy end-to-end: handle visible, wait terminal, partial failure, restart mid-operation and `interrupted` after a kill between handle write and task submit; verify `go test ./internal/cli/ ./pkg/core/ ./pkg/control/ -count=1`.
- [x] 6.2 Rewrite `docs/for-developer/control-protocol.md`: async remove/copy/sync, operations endpoints, states, wait/cancel/events, retention/idempotency window; fix the stale `PUT` chunk-upload client recipe to the protocol v2 upload session; verify `scripts/ci/check-docs.sh`.
- [x] 6.3 Update `docs/for-user/cli.md` (`--detach`, waiting behavior, operation ID, timeout) and `docs/for-developer/architecture.md` (operation handles vs task journal vs write-operation records); verify `scripts/ci/check-docs.sh`.
- [x] 6.4 Run `gofmt -l`, `go vet ./...`, targeted tests and the full `scripts/ci/check-all.sh`; verify exit 0 and `== local CI check passed ==`.
- [x] 6.5 Run `openspec validate add-long-operation-handles --strict` and `openspec validate --all`; verify all changes valid.
- [x] 6.6 Acceptance check against the specs: default `fs rm -r`/`fs cp -r`/`fs sync` output and exit codes unchanged; detached mode returns a queryable handle; cancel leaves applied effects and reports partial; terminal handle retention/pruning observable; events reconnect from a sequence and never lose the terminal state; no remote work is replayed after restart. Record the evidence (commands/observed output) in the change or the verification task's notes.
