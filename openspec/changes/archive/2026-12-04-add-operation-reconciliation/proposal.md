## Why

Durable write operations now survive restarts and expose `reconciliation_required` records, but there is no way for an operator to act on them: the only recovery path is the one-shot classification at Core startup. A write whose outcome could not be proven stays pending forever, and the documented `qrypt core ops reconcile` entry point does not exist yet. Operators need a safe, explicit way to re-check those records and either settle them or abandon them without guessing.

## What Changes

- Add `qrypt core ops reconcile` as an explicit, read-only-by-default reconciliation pass: it re-classifies pending records against current filesystem facts and reports what it would do.
- Add an optimistic opt-in (`--apply`) that settles only the records whose postcondition can be verified now: applied records become `completed`, provably absent records become retryable `absent`; records that remain unprovable stay `reconciliation_required` and are never rewritten.
- Add an explicit abandon path (`--forget`) for records an operator decides to stop tracking; forgotten records become a visible terminal state with an audit note and never cause a remote write.
- Keep the existing safety contract: reconciliation never executes a remote mutation, skips operation IDs that are currently in flight, is idempotent, and reports through human and `--json` output.
- Surface the new command in `core ops` help, i18n catalogs, and user/developer docs.

## Capabilities

### New Capabilities

- `operation-reconciliation`: explicit operator reconciliation of durable write-operation records (dry-run reporting, verified settling, in-flight skipping, explicit abandon, idempotent repeat).

### Modified Capabilities

- `durable-write-operations`: the recovery requirement gains an operator-initiated reconciliation path; automatic startup classification and the never-rewrite rule stay unchanged.

## Impact

- CLI: `internal/cli/core/ops.go` gains `reconcile`; `core status` pending counts already expose the queue.
- Control plane: `pkg/control` gains a reconcile endpoint plus store support for the abandoned terminal state; classification is reused from `operation_wire.go`.
- Store: `pkg/control/operation_store.go` accepts a new terminal state and keeps it out of retention pruning.
- Docs/i18n: `docs/for-user/cli.md`, `docs/for-developer/architecture.md`, `core ops` help catalogs.
- No new dependencies, no disk-format break for existing records, no remote writes from reconciliation.
