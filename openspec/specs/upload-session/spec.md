# upload-session Specification

## Purpose
Defines the resumable, single-write-path chunked upload contract of the resident Core data plane, so CLI, gateway, FUSE and desktop clients upload through one session shape instead of the legacy create/write/flush trio.

## Requirements

### Requirement: Upload chunks are accepted at an explicit offset

The Core data plane MUST expose `POST /v1/fs/upload?path=<path>&offset=<n>` which accepts one chunk body and records it at byte offset `<n>`. At offset `0` the request MUST create or restart the target file; at any other offset the target MUST already exist and the offset MUST equal the currently accepted byte count, otherwise the request MUST fail with a stable `upload_offset_mismatch` error that reports the accepted count. A chunk request MUST NOT publish the upload: only `commit` makes the accumulated bytes visible (including remote publication for staging-based mounts). The response MUST report the accepted byte count.

Every chunk request MUST carry an `X-Qrypt-Operation-Id`; a retry with the same ID and the same path/offset/content MUST replay the recorded result without writing again. If the chunk's remote effect cannot be proven, the response MUST expose the existing `outcome_unknown` contract instead of reporting success.

#### Scenario: First chunk creates, later chunks append

- **WHEN** a client sends chunk 0 with the first 8 MiB of a file, then chunk 8 MiB with the next part
- **THEN** both requests accept their bytes and report the new accepted count
- **AND** neither request publishes the upload or makes a partial file visible as complete

#### Scenario: Offset gap is rejected with the accepted count

- **WHEN** a client sends a chunk at an offset that is not the currently accepted byte count
- **THEN** the request fails with a stable `upload_offset_mismatch` error carrying the accepted count
- **AND** no bytes are written by that request

#### Scenario: Chunk retry replays instead of writing twice

- **WHEN** a chunk request succeeds but the client loses the response and retries with the same operation ID and content
- **THEN** the Core returns the recorded result and does not write the chunk again

#### Scenario: Unknown chunk outcome is surfaced

- **WHEN** a chunk's remote effect cannot be proven (timeout or disconnect)
- **THEN** the response carries `outcome_unknown` and the operation ID
- **AND** the Core does not report the chunk as accepted or silently retry it

### Requirement: Commit publishes the upload and can wait for it

The Core data plane MUST expose `POST /v1/fs/upload/commit?path=<path>` which flushes the accumulated bytes and makes the path visible with the existing upload semantics. Commit MUST be idempotent, MUST report the final accepted size and whether an upload task is still pending, and MUST NOT require a durable operation record. When `wait=true` is supplied, commit MUST wait for the path's pending upload work up to the existing default wait budget and MUST return a timeout error when it is not settled in time.

#### Scenario: Commit publishes the file

- **WHEN** a client commits after its last chunk
- **THEN** the path reports the full size and normal upload/visibility behavior
- **AND** the response reports whether an upload task remains pending

#### Scenario: Repeated commit is harmless

- **WHEN** a client retries commit after a lost response
- **THEN** the call succeeds and does not create a second upload or corrupt the accepted size

#### Scenario: Commit with wait times out visibly

- **WHEN** commit is called with `wait=true` and the upload does not settle within the budget
- **THEN** it returns a timeout error rather than a success

### Requirement: Upload status supports resume from the accepted size

The Core data plane MUST expose `GET /v1/fs/upload/status?path=<path>` reporting the accepted size, modification time and whether an upload is pending, so an interrupted upload can resume at the accepted size instead of restarting. The request MUST return the existing not-found error for a path that does not exist.

#### Scenario: Interrupted upload resumes from accepted size

- **WHEN** an upload is interrupted after the Core accepted N bytes and the client asks for status
- **THEN** status reports an accepted size of N
- **AND** the client can continue with a chunk at offset N

#### Scenario: Status of a missing path is not-found

- **WHEN** status is requested for a path that does not exist
- **THEN** the Core returns the existing not-found error

### Requirement: The legacy write trio is retired behind a versioned protocol

The control socket MUST NOT expose `POST /v1/fs/create`, `/v1/fs/write` or `/v1/fs/flush` as write entry points after this change. Those routes MUST answer `410 Gone` with a stable `endpoint_retired` code and a message pointing at `/v1/fs/upload` for one minor release. The Core MUST advertise `protocol_version` 2 and capabilities MUST advertise `fs.upload`, `fs.upload.commit` and `fs.upload.status` in place of `fs.write`; clients MUST discover upload support from capabilities and MUST NOT depend on the retired routes. A Core speaking the old protocol version MUST be rejected by the CLI with the existing restart guidance rather than silently mixing wire shapes.

#### Scenario: Retired route answers 410

- **WHEN** an old client posts to `/v1/fs/write`
- **THEN** the Core answers `410 Gone` with `endpoint_retired`
- **AND** does not write any bytes

#### Scenario: Capabilities advertise the upload session

- **WHEN** a client reads `/v1/control/capabilities`
- **THEN** it sees `protocol_version` 2 and the `fs.upload` features
- **AND** `fs.write` is no longer advertised

#### Scenario: Mismatched protocol is refused

- **WHEN** the CLI finds a resident Core speaking protocol version 1
- **THEN** it reports that the Core must be restarted
- **AND** does not fall back to the retired write endpoints
