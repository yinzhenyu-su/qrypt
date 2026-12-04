## 1. Protocol and capabilities

- [x] 1.1 Bump `pkg/control/command.go` `ProtocolVersion` to 2 and update `capabilityFeatures()` to advertise `fs.upload`, `fs.upload.commit`, `fs.upload.status` instead of `fs.write`.
- [x] 1.2 Update the CLI protocol-mismatch error for a v1 Core to require a Core restart and never fall back to retired write routes; cover it in `internal/cli` tests.
- [x] 1.3 Keep `create`/`write`/`flush` routes registered as `410 Gone` with code `endpoint_retired`; remove them from `isFSMutation` and delete their durable-operation handling.
- [x] 1.4 Update `pkg/control/surface_test.go` (and any capability golden output) for the new feature set and protocol version.

## 2. Core data plane

- [x] 2.1 Add `POST /v1/fs/upload` chunk handler: validate `path`/`offset`, create at 0 and require `offset == accepted size` otherwise (409 `upload_offset_mismatch` with accepted count), enforce `MaxWriteBytes`, and write through the durable-operation wrapper with kind `upload` (intent: path/offset/length/digest).
- [x] 2.2 Add `POST /v1/fs/upload/commit` handler: `FSService.Flush` plus optional `WaitPath` within the existing budget; idempotent; returns final size, pending flag and task identifier when available.
- [x] 2.3 Add `GET /v1/fs/upload/status` handler: `Stat` size/mtime plus pending state from `PendingUploads`; map missing path to the existing not-found error.
- [x] 2.4 Extend recovery classification for kind `upload`: applied when the recorded byte range hashes to the recorded digest, unknown when unobservable or mismatched; replay returns the recorded accepted count.
- [x] 2.5 Add `pkg/control` unit tests for offset gaps, replay-without-rewrite, unknown outcomes, commit idempotency, status, retired 410 routes and route precedence.

## 3. Client capability

- [x] 3.1 Add `vfs.UploadWriter` (`Upload(ctx, path, offset, io.Reader) (accepted int64, err error)`) and implement it on `*vfs.VFS` without flushing.
- [x] 3.2 Implement `(*fsclient.FS).Upload` with 8 MiB chunks and per-chunk stable operation IDs derived from a base ID passed via `WithOperationID` plus the offset; delete `fsclient` `Create`/`WriteAt`/`Flush`.
- [x] 3.3 Extend `pkg/syncer/capabilities_test.go` with a `vfs.UploadWriter` row asserting `*vfs.VFS`, `*vfs.Namespace` and `*fsclient.FS` all implement it.

## 4. Migrate in-tree writers

- [x] 4.1 Switch `internal/cli/fs` put (`transfer.go`, `write.go`) to `vfs.UploadWriter` plus commit/wait; keep a `vfs.Writer` fallback for non-Core filesystems.
- [x] 4.2 Switch `pkg/syncer` `copyVFSFile`/`PutFile` to `vfs.UploadWriter` with the existing `Create`/`WriteAt`/`Flush` fallback.
- [x] 4.3 Switch the HTTP gateway `coreClient` to upload/commit/status, stream request bodies in chunks, drop the trio proxies, and update gateway tests.
- [x] 4.4 Verify the FUSE and in-process write paths are unaffected and remove dead client-side trio code and tests.

## 5. Tests and documentation

- [x] 5.1 Retarget the crash harness to upload chunk crash points (intent/started/result) and keep the mutation crash matrix green.
- [x] 5.2 Add a CLI integration test for a resumable `fs put` (status then chunk at the accepted size, final content matches) and for offset-gap rejection.
- [x] 5.3 Update `docs/for-developer/control-protocol.md` (protocol 2, chunk/commit/status recipe, 410 trio) and the `fs put` section of `docs/for-user/cli.md` (resume and restart requirements).
- [x] 5.4 Update user-visible help/error strings and i18n catalogs; run `python3 scripts/schema/gen-cli-i18n.py` and `scripts/schema/check-cli-i18n.py`.
- [x] 5.5 Run `gofmt`, `go vet`, targeted tests, `scripts/ci/check-docs.sh`, `openspec validate add-upload-session --strict`, and `scripts/ci/check-all.sh`.
- [x] 5.6 Benchmark `fs put` on a local mount and a staging mount before/after; record the numbers and confirm no regression.

## 6. Acceptance

- [x] 6.1 A v2 Core advertises the upload capabilities, a v1 client/Core mismatch is refused with restart guidance, and the trio answers `410 endpoint_retired`.
- [x] 6.2 The upload session contract holds end to end: chunks at explicit offsets, resume from status, replay without rewriting, unknown surfaced, commit publishes, status reflects pending uploads.
- [x] 6.3 No in-tree writer still calls create/write/flush (`grep` clean outside the retired handlers and the FSService).
- [x] 6.4 `scripts/ci/check-all.sh` is green and the change validates strictly.
