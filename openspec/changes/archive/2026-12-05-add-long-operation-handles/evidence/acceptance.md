# Acceptance evidence: long operation handles

Recorded 2026-12-05 on the change worktree.

## Commands and observed results

```
go test ./pkg/control/ ./pkg/core/ ./pkg/syncer/ ./internal/cli/ -count=1
ok  github.com/yinzhenyu/qrypt/pkg/control
ok  github.com/yinzhenyu/qrypt/pkg/core
ok  github.com/yinzhenyu/qrypt/pkg/syncer
ok  github.com/yinzhenyu/qrypt/internal/cli

python3 scripts/schema/check-cli-i18n.py
cli i18n ok: 1054 keys (912 translated, 142 examples)

scripts/ci/check-docs.sh
== docs check passed ==
```

## Spec-by-spec checks

| Requirement | Evidence |
| --- | --- |
| Async rm/cp returns a durable handle | `TestFsDetachedRemoveAndCopy` (CLI + in-process Core) prints the handle, waits to `succeeded`; `TestAsyncRemoveCreatesHandle`, `TestAsyncCopyCreatesHandle` |
| Same id replays, different fingerprint conflicts | `TestAsyncReplaySameID` (one submit, `replayed=true`); store tests `TestOperationHandleStoreReplayAndConflict` |
| Progress and partial outcomes | `TestFinalizeHandleMapsTaskOutcomes` (partial is never `succeeded`); `TestLongOperationEndpoints` (wait timeout keeps running) |
| Cancel leaves applied effects, reports counts | `TestLongOperationEndpoints` (cancel → `canceled`), `TestFinalizeHandleMapsTaskOutcomes` canceled counts, `CancelOperation` tests |
| Restart recovery without replay | `TestLongOperationRecoveryWithoutRecordedTask` (`interrupted`, no task), `TestLongOperationRecoveryConvergesFromTerminalTask`, `TestLongOperationCancelAfterTerminalIsIdempotent` |
| Bounded retention, idempotency window | `TestOperationHandleStoreRetention` (terminal only, 7d / 10k) |
| Events stream and reconnect | `TestLongOperationEventsStream` (snapshot, terminal event, `after=revision-1` reconnect) |
| Core-executed sync | `TestCoreSyncDryRunReportsPlan`, `TestCoreSyncOperationCopiesFiles`, `TestCoreSyncRecoveryWithoutSessionMarksInterrupted`, CLI `TestFsSync*` |
| Core sync rejects local paths | `TestCoreSyncOperationRejectsLocalPath`, `TestSyncOperationRequiresVirtualPaths` |
| Capabilities | `TestCapabilitiesReportFeaturesAndMounts` plus sync-capable service asserting `fs.operations`, `fs.operations.stream`, `fs.sync.operation`; `fs.write` stays absent |
| Default CLI output and exit codes unchanged | existing `TestFsSync*` and `fs rm`/`fs cp` suites pass with the Core path; detach is opt-in |
