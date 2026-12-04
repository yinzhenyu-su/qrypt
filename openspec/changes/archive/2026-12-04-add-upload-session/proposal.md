## Why

The Core data plane still exposes the legacy `create` / `write` / `flush` trio as the only way to upload: every client must know the three-call dance, every request flushes, and a retried request cannot resume where the last accepted byte ended. The HTTP gateway v2 already hides this behind a single upload endpoint (`POST /v1/fs/upload?path=&offset=`), so the product has two write paths and the reference protocol can only promise one. P1 of the control protocol — "remove polling and blocking, one write path" — is blocked on bringing that same session shape to the control socket and retiring the legacy trio.

## What Changes

- Add a resumable chunked upload session on the Core data plane:
  - `POST /v1/fs/upload?path=&offset=` streams one chunk body at `offset` (creates the file at offset 0, appends otherwise) and returns the accepted byte count without publishing the upload yet.
  - `POST /v1/fs/upload/commit?path=&wait=` publishes the accumulated bytes (`flush`, optional path wait) and returns the final size / pending state.
  - `GET /v1/fs/upload/status?path=` reports the accepted size, latest mtime and whether an upload is still pending, so an interrupted upload resumes from the accepted size.
- Every chunk request is a durable write operation: it carries a stable `X-Qrypt-Operation-Id`, replays on retry, and its recorded postcondition is the byte range hash — satisfying the durable-write-operations contract end to end. `commit` is idempotent and does not need a durable record.
- **BREAKING**: remove `POST /v1/fs/create`, `/v1/fs/write`, `/v1/fs/flush` from the control socket and bump `ProtocolVersion` to 2; the retired routes answer `410 Gone` with a pointer to `/v1/fs/upload` for one release. `capabilities.features` replaces `fs.write` with `fs.upload`, `fs.upload.commit`, `fs.upload.status`.
- Add an optional `vfs.UploadWriter` capability (`Upload(ctx, path, offset, reader) (size, err)`), implemented by both the in-process VFS and the Core data-plane client, and migrate `fs put`, `fs sync`/`syncer` and `internal/httpapi` onto it. The legacy `create`/`write`/`flush` client methods are removed from `pkg/fsclient`; `pkg/control`'s server-side `FSService` keeps them because the upload handler composes them.
- Cache/pending semantics are unchanged: atomic visibility still happens at commit/`flush`, and `wait` keeps its current meaning.

## Capabilities

### New Capabilities
- `upload-session`: wire-level resumable chunked upload over the Core data plane — chunk/commit/status endpoints, operation-ID replay, resume, and retirement of the legacy write trio.

### Modified Capabilities
- `durable-write-operations`: the mutation entry-point list changes: the upload chunk request replaces `create`/`write`/`flush` as the durable write entry, and its postcondition is defined over the requested byte range.

## Impact

- `pkg/control`: `fs.go` handlers/client, `command.go` routes, `surface.go` features, `operation_wire.go` intent/classification for the chunk entry, crash harness/tests.
- `pkg/fsclient`: upload session client, chunking/replay/resume, removal of legacy create/write/flush methods.
- `pkg/vfs`: new `UploadWriter` capability; in-process VFS implementation.
- `pkg/syncer` and `internal/cli/fs`: use `UploadWriter` when available, keep the `vfs.Writer` fallback for in-process filesystems.
- `internal/httpapi`: gateway upload handler proxies the new Core endpoints instead of composing create/write/flush.
- `docs/for-developer/control-protocol.md`, `docs/for-user/cli.md` (if command help changes), i18n if any help text changes.
- Protocol compatibility: resident Cores speaking protocol v1 are rejected by the CLI with the existing "restart the Core" hint; external clients must move to `/v1/fs/upload`.
