## 1. Store and classification groundwork

- [x] 1.1 Add terminal state `abandoned` and a `Abandon(rec, code, message)` transition in `pkg/control/operation_store.go`, reject it for non-`reconciliation_required` records, keep it out of `Pending()` and out of retention cleanup; unit tests cover accepted/rejected transitions and retention; `go test ./pkg/control/ -run TestOperationStore` passes
- [x] 1.2 Fix the pending view: add a "needs attention" predicate (`intent`/`started`/`reconciliation_required`), make `state=pending` select it, and compute the `pending` counter from it; add regression tests that `ops list --state pending` and `core status --json` include a real pending record; `go test ./pkg/control/ ./internal/cli/` passes
- [x] 1.3 Handle `abandoned` in `OperationStore.Begin` by returning `ErrOperationUnknown` (never execute a remote write); unit test asserts retry of an abandoned ID is refused; `go test ./pkg/control/ -run TestOperationStore` passes
- [x] 1.4 Add a reconciliation classifier wrapper in `pkg/control/operation_wire.go` that runs `classifyOperation` for `started` and `reconciliation_required` records (and settles `intent` as `absent` without touching the remote), skips IDs present in the in-flight set, honors ctx cancellation, and returns per-record outcomes without mutating; unit tests cover applied/absent/unobservable/in-flight/intent outcomes; `go test ./pkg/control/` passes

## 2. Control endpoint

- [x] 2.1 Add `POST /v1/operations/reconcile` (request `{apply, forget, reason}`; `apply=false` is read-only; `forget` requires `apply=true`) returning a stable report of per-record outcomes and counters; resolve the `reconcile` path segment before the operation-ID lookup and register it in `pkg/control/command.go`; tests cover dry-run, apply, forget, invalid forget target, idempotent repeat, and that POST to the path is not treated as an ID; `go test ./pkg/control/ -run TestReconcile` passes
- [x] 2.2 Add `Client.ReconcileOperations(ctx, req)` in `pkg/control/operation_client.go` and cover error mapping; `go vet ./pkg/control/` passes

## 3. CLI

- [x] 3.1 Add `qrypt core ops reconcile` (`--apply`, `--forget ID` repeatable, `--reason`, `--json`) in `internal/cli/core/ops.go`; human output prints per-record id/kind/path/state/outcome and unresolved count; `--json` prints the stable report; integration test covers dry-run then `--apply` then `--forget` against a real in-process Core; `go test ./internal/cli/ -run TestCoreOpsReconcile` passes
- [x] 3.2 Update `core ops` group help/examples and error messages for "nothing to reconcile" and "record is not reconciliation_required"; `go test ./internal/cli/ -run TestCoreOps` passes

## 4. Docs, i18n, and verification

- [x] 4.1 Add i18n keys for the new command, flags, and report fields in `schema/i18n/cli.en.json` / `cli.zh-CN.json`, regenerate `internal/cli/i18n/catalog_gen.go` with `scripts/schema/gen-cli-i18n.py`, and pass `scripts/schema/check-cli-i18n.py`
- [x] 4.2 Update `docs/for-user/cli.md` core ops section (dry-run default, `--apply`, `--forget`, never-rewrite guarantee, abandoned visibility) and `docs/for-developer/architecture.md` (reconciliation path and abandoned state); `scripts/ci/check-docs.sh` passes
- [x] 4.3 Run `gofmt -l` on changed Go files, `go vet ./pkg/control/ ./internal/cli/`, targeted package tests plus `scripts/ci/check-all.sh`; the check prints `== local CI check passed ==`
- [x] 4.4 Verify no new remote writes: run the integration test with a stub FSService and assert only Stat/ReadStream calls occur during reconcile; test asserts zero mutation calls
