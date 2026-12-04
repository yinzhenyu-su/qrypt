# Design: add-upload-session

## Context

P1 of the control protocol roadmap is "one write path". The control socket today still writes through `create` / `write` / `flush` (one request per 256 KiB, a separate flush request, and a random operation ID per call), while the HTTP gateway v2 already uploads through a single `POST /v1/fs/upload` endpoint. Keeping both shapes blocks:

- a resumable upload when a transfer is interrupted;
- stable operation IDs across retries of one chunk;
- eventually deleting the legacy trio and treating the upload session as the only write entry point.

This design keeps the Core a single-owner process with no new storage: sessions are stateless, chunk writes reuse the durable operation records introduced by `durable-write-operations`, and publication stays a single explicit commit.

## Decisions

### D1 — A session is a path plus an accepted byte count, not server state

`POST /v1/fs/upload?path=<p>&offset=<n>` accepts one chunk body for `<p>` at byte offset `<n>`. At `offset=0` the request creates or restarts the path; at any other offset the path must exist and `<n>` must equal the currently accepted byte count, otherwise the request fails with `409 upload_offset_mismatch` carrying the accepted count. Nothing is published until commit; the response reports the new accepted count.

There is no session object, no expiry and no per-upload bookkeeping in the Core beyond the file's own size. Resume is `GET /v1/fs/upload/status?path=` followed by a chunk at the reported size. This mirrors the existing gateway endpoint, survives Core restarts for free, and avoids a second lifecycle to garbage-collect. The cost is that two concurrent writers of the same path cannot interleave chunks: the second one gets a mismatch and must restart. That is acceptable because a path has one logical writer at a time and the single-owner Core serializes requests anyway.

Chunk bodies are limited by the existing `MaxWriteBytes` (64 MiB) for every client; the Core rejects larger bodies without writing. `fsclient` uses 8 MiB chunks.

### D2 — A chunk is a durable write operation

Each chunk goes through the existing durable-operation wrapper (`pkg/control/operation_wire.go`): the client supplies a stable `X-Qrypt-Operation-Id` for the chunk, and a retry with the same ID, offset and content replays the recorded result without writing again.

- `kind`: new value `upload`; the intent stores `path`, `offset`, chunk length and the SHA-256 of the chunk body (no content bytes).
- fingerprint: `method`, `path`, `offset`, `length` and chunk digest, so a different chunk at the same offset is a conflict rather than a replay.
- postcondition: re-reading `[offset, offset+length)` from the path must hash to the recorded digest. Recovery classifies `applied` when it matches, `unknown` when it cannot be observed or does not match, and never rewrites the range automatically.
- a completed chunk result stores the accepted count so replay answers with the same accepted offset.

Commit is deliberately *not* a durable operation: it is a flush of bytes that are already recorded by their chunk operations, and re-running flush on an already flushed path is harmless. Wrapping it would add a record with no meaningful postcondition.

### D3 — Commit publishes; status supports resume

- `POST /v1/fs/upload/commit?path=<p>&wait=<bool>` calls `FSService.Flush` (the existing publication path, including remote upload scheduling on staging mounts) and optionally `WaitPath` with the existing wait budget. It returns the final size, pending flag and (when available) the upload task identifier. It is idempotent.
- `GET /v1/fs/upload/status?path=<p>` reports size, modification time and pending flag from `Stat` + `PendingUploads`, and maps a missing path to the existing not-found error.

### D4 — One optional client capability: `vfs.UploadWriter`

```go
// UploadWriter is implemented by filesystems that accept a resumable byte
// stream as chunks at explicit offsets. Upload does not publish the file;
// callers commit separately.
type UploadWriter interface {
    Upload(ctx context.Context, path string, offset int64, r io.Reader) (accepted int64, err error)
}
```

- `*vfs.VFS` implements it inside the Core by creating at offset 0 (truncating), checking the accepted size otherwise, and writing the reader in bounded chunks with `WriteAt`; it never flushes.
- `*fsclient.FS` implements it by walking the reader in 8 MiB chunks and calling `POST /v1/fs/upload`; each chunk's operation ID is derived from a per-transfer base ID supplied through `WithOperationID` plus the offset, so retrying one chunk reuses its ID while different chunks do not collide.
- `pkg/syncer` and `internal/cli/fs` prefer `vfs.UploadWriter` and fall back to the existing `Create`/`WriteAt`/`Flush` sequence for filesystems that do not implement it (the FUSE passthrough path and third-party test filesystems). This preserves one write path where the Core is involved without breaking every `vfs.Writer` implementer.
- `pkg/syncer/capabilities_test.go` grows a row for `vfs.UploadWriter`: in-process `*vfs.VFS`, `*vfs.Namespace` and `*fsclient.FS` must all report it, so a future capability addition cannot silently degrade on the Core client only.

### D5 — Protocol 2 and retirement of the trio

- `pkg/control/command.go` bumps `ProtocolVersion` to 2; `capabilityFeatures()` advertises `fs.upload`, `fs.upload.commit` and `fs.upload.status` and stops advertising `fs.write`.
- The CLI keeps its existing protocol-version check and now tells the user to restart a Core speaking v1; it never falls back to the retired endpoints.
- `create` / `write` / `flush` stay registered for one minor release but answer `410 Gone` with code `endpoint_retired` and a message pointing at `/v1/fs/upload`. Their durable-operation classification is removed from the mutation set; the underlying `FSService` methods stay because the upload handler composes from them.
- The HTTP gateway switches its `coreClient` to the new endpoints, streams the request body in chunks, and reports commit/status; it no longer proxies the trio.

### D6 — Failure and retry behavior

- Offset gaps, a body over the limit, and a missing path are 4xx and write nothing.
- A chunk whose remote effect cannot be proven surfaces `outcome_unknown` with its operation ID; it is settled later through recovery or `core ops reconcile`, never by an automatic retry.
- A client resuming after an interrupted transfer reads status first and continues at the accepted size, so committed bytes are never uploaded twice.
- Commit retries are safe; a retry after a lost commit response returns the same size/pending view.

## Risks / Trade-offs

- **BREAKING wire change.** A new CLI cannot talk to a v1 Core and an old CLI cannot write to a v2 Core. Mitigation: the version check already refuses mismatches with restart guidance, the retired routes answer a clear 410 for one minor, and release notes call out the Core restart requirement. Disk format and operation records are unchanged, so rollback only needs a restart with the older binary (and a stopped newer Core).
- **No true session identity.** Two writers of one path cannot interleave; a resume after a client crash relies on status being accurate. That matches today's semantics (one writer per path) and avoids Core-side GC.
- **More operation records.** Every chunk writes a record; large files produce many records, but completed records are pruned after the existing 7-day / 100k bound while pending records are retained.
- **Chunk sizing.** 8 MiB trades request count for per-request body memory; the 64 MiB server cap remains the safety limit. Benchmarks for `fs put` on local and staged mounts decide whether 8 MiB is right before the change lands.
- **Fallback duplication.** Keeping a `Create`/`WriteAt`/`Flush` fallback means two client implementations exist for one release; tests must cover both where fallback is reachable.

## Migration Plan

1. Land the Core endpoints, protocol bump and retirement handling together; restarting the Core is required.
2. Update `fsclient`, `fs put`, `syncer` and the gateway in the same change so no in-tree client keeps using the trio.
3. Keep the trio routes 410 for one minor; remove them afterward.
4. Document the restart requirement and the resume recipe in `docs/for-developer/control-protocol.md` and the `qrypt fs put` section of `docs/for-user/cli.md`.
5. No data migration: existing pending uploads and operation records are untouched; an interrupted upload simply resumes at its current accepted size.

## Open Questions

- Should the Core classify a `started` chunk lazily on `Begin` (cheap range hash) instead of waiting for startup recovery/reconcile? Deferred: recovery plus `core ops reconcile` already covers it, and lazy classification would add a read to every retried chunk.
- Should `upload` be a new operation kind or a `write` intent with an offset? A distinct kind keeps the postcondition and fingerprints unambiguous; revisit only if the kind list grows again.
