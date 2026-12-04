## Context

Durable write operations are recorded as JSON files in `<state dir>/operations/` by `pkg/control` (`operation_store.go`) and settled by the write handler (`operation_wire.go`). On Core startup, `CommandServer.RecoverOperations` classifies unfinished records with `classifyOperation`, which compares the recorded intent against the current `FSService` state and reuses existing postconditions (stat, size, range hash, mtime). Records that cannot be classified stay `reconciliation_required` and are only visible through `ops list/show`, `core status`, and query endpoints. The documented follow-up entry point `qrypt core ops reconcile` does not exist.

The Core is the single writer of the state directory, and the operator communicates through the CLI, which already reaches the control plane through the data-plane client (`pkg/control/operation_client.go`). Reconciliation must therefore run inside the Core process, where it can see `opStore`, the live `FSService`, and the in-flight operation set.

## Goals / Non-Goals

**Goals:**
- Add an explicit reconciliation pass that reuses the existing classification rules and never performs a remote write.
- Make dry-run the default and make every applied transition visible, idempotent, and auditable.
- Let an operator abandon a record that cannot ever be proven, without silently deleting it.

**Non-Goals:**
- No automatic background reconciliation or retry; startup classification is unchanged.
- No changes to write request/response contracts or to record duration retention for completed records.
- No remote-write replay, rollback, or "retry anyway" action.
- No new state-directory format for existing record fields; only a new terminal state value.

## Decisions

### Reconciliation runs in the Core, not in the CLI

The CLI calls a control endpoint; the Core classifies and, with opt-in, persists transitions.

Rationale: the CLI cannot see the live `FSService` or the in-flight map, and the single-owner rule means only the Core may write the store. A CLI-side implementation would either guess or bypass ownership.

Alternative considered: have the CLI list records via `ops list --json` and call existing endpoints per record. Rejected because classification state and persistence would then be split across processes and the in-flight check would be racy.

### Fix the pending view first (review finding)

Review of the shipped P0 found two visibility defects that must be fixed before the operator workflow is usable: `GET /v1/operations?state=pending` compares the filter against the literal state string, so it never matches; and the `pending` counter uses `Terminal()`, which currently includes `reconciliation_required`, so `core status` reports zero pending records exactly when an operator most needs them. Reconciliation and the documented "unknown is visible" contract both depend on a correct pending view.

Decision: add an explicit "needs attention" predicate (`intent`, `started`, `reconciliation_required`), use it for the pending counter and make `state=pending` select it; `Terminal()` stops covering `reconciliation_required` and gains the new `abandoned` state. Covered by regression tests with a real pending record, not only the empty queue.

### One endpoint: `POST /v1/operations/reconcile`

Request body: `{"apply": bool, "forget": [operation IDs], "reason": string}`. Response is a report with one entry per examined record (`id`, `kind`, `path`, `state`, `outcome`, `error`) plus applied/forgotten counters.

The `reconcile` path segment is resolved before the `/v1/operations/{id}` lookup; otherwise the handler would treat it as an operation ID and answer method-not-allowed. The handler accepts only POST and is registered alongside the existing operations routes on the local control socket (owner-only, like all other writes).

Rationale: a single request makes the operation deterministic from the client's perspective and lets the Core hold its in-flight lock while applying. `apply=false` is a pure read even if `forget` is set? No: `forget` is itself a mutation, so it requires `apply=true`; the CLI rejects `--forget` without `--apply`.

Alternative considered: separate GET preview and POST apply endpoints. Rejected as two requests could interleave with writes; the preview/apply split is preserved by the `apply` flag instead.

### Classification is the existing `classifyOperation`

No new postcondition logic is introduced: reconciliation and startup recovery share one function, so they cannot drift apart. Reconciliation differs from startup recovery only in (a) it runs over `intent`, `started` and `reconciliation_required` records, (b) it skips IDs present in the in-flight map, and (c) it can persist `absent` transitions with a recovery note in addition to completed ones. An `intent` record has a provable postcondition: the started marker was never written, so reconciliation settles it as `absent` (same conclusion startup recovery already draws).

### Retry of an abandoned record is never allowed

`OperationStore.Begin` gains an explicit `abandoned` branch that returns `ErrOperationUnknown` (mapped to `outcome_unknown`). Without it, the default branch returns an internal error that clients would see as a failure rather than a refused retry.

### Abandonment uses a new terminal state `abandoned`

The store accepts a transition from `reconciliation_required` to `abandoned` with an audit note (`result.code=forgotten_by_operator`, optional reason/message). `abandoned` is terminal, excluded from pending, included in `ops list --state abandoned`, and skipped by retention cleanup (which only prunes completed records). The transition is rejected for `completed`/`absent`/`intent`/`started` records.

Rationale: deleting the record would lose the audit trail and let a later retry with the same ID silently execute; keeping `reconciliation_required` would leave it permanently in the pending queue. A distinct terminal state keeps both invariants.

Alternative considered: reuse `absent` for abandonment. Rejected because `absent` means "provably no effect, retry is safe"; abandonment means "unknown, do not retry".

### Dry-run output is part of the contract

Both human and `--json` output include the would-be outcome even in dry-run, and `--apply` prints the same table plus the settled state. `--json` shape is stable and covered by tests so scripts can gate on unresolved records.

## Risks / Trade-offs

- [Operator applies reconciliation while a write with the same ID is being retried] → the Core skips IDs in the in-flight set; a retry after settlement replays the recorded completed/absent result.
- [Classification depends on live filesystem facts that may be slow for large files] → reconciliation reads ranges only for `write` records and honors the request context; a timeout leaves the record pending and reports it as unobservable.
- [Abandoning a record may hide a remote write that did land] → the record remains queryable with an audit note, and docs state that abandonment is an operator decision, not a recovery conclusion.
- [A future record-schema change could add states reconciliation does not understand] → reconciliation reports unknown states as unresolved and never mutates them; schema version is validated by the store.
- [Abandoned records are never pruned and count toward the record cap] → abandonment is an explicit operator action, so growth is bounded by operator behaviour; docs call out that abandoned records stay queryable and that the cap only evicts completed records. A future maintenance command can revisit this if abandonment becomes common.
- [The control socket has no per-user identity] → the abandoned audit note records time and an operator-provided reason; the existing local-owner security model (only the owner can reach the socket) is unchanged.

## Migration Plan

No migration: existing on-disk records are read as-is, the new state is additive, and old binaries never see the endpoint or the state. Rollback is removing the new command/endpoint; records already abandoned remain readable by older binaries as unknown JSON and are ignored by them.

## Open Questions

None blocking; whether to surface percentage/queue metrics for reconciliation can be decided later.
