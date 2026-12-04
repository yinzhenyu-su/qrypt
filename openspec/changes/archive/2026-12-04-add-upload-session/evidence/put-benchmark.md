# `fs put` benchmark: retired trio vs upload session

Measured 2026-12-04 on macOS (darwin/arm64), local `localfs` mount, 8 MiB
source file, 5 runs each, Core started lazily per run (cold process, warm
page cache). Both binaries built from this repository; the baseline is
`3d17118` (protocol v1, `create`/`write`/`flush`), the candidate is the
`add-upload-session` working tree (protocol v2).

Config: localfs root under a temp directory, `upload_delay = "1ms"`,
`delete_delay = "1ms"`, default chunk sizing. The command was

```text
qrypt fs --config qrypt.toml put --wait-timeout 60s bench8.bin /local/bench8.bin
```

| Version | Runs (s) | Median | Throughput |
| --- | --- | --- | --- |
| baseline (`3d17118`) | 1.43, 1.35, 1.32, 1.29, 1.49 | 1.348 s | 5.9 MiB/s |
| upload session (v2) | 0.238, 0.249, 0.237, 0.235, 0.234 | 0.237 s | 33.8 MiB/s |

The session path is about 5.7x faster for the same file: the baseline sent 32
sequential 256 KiB `write` requests (each a durable operation with its own
fsync), while the session sends one 8 MiB chunk and one commit.

## Caveats

- Files at or above the large-upload quiet threshold (16 MiB) wait for the
  scheduler's 60 s quiet window before the upload starts, on both paths. A
  64 MiB run therefore takes about a minute; that is the pending-upload
  stability policy, not a regression of this change.
- No staging mount could be measured offline: every in-repo driver advertises
  `drive.CapabilitySourceUploader`, so direct upload is selected and a staged
  upload needs a driver (or a remote) without that capability. The wire
  contract and the client code are identical in both modes; only the pending
  scheduler's direct/staging decision differs, so the local numbers above
  reflect the request count removed by this change.

## Reproducing

`scripts/dev/put-benchmark.py` automates this comparison: it builds the current
checkout (or accepts `--candidate`/`--baseline` binaries), writes a payload,
gives each binary its own config/work/remote tree under `/tmp`, runs cold-start
`fs put` calls (Core stopped between runs), verifies the remote size, and prints
medians and the throughput ratio. A 3-run spot check of the same pair produced
1.279 s vs 0.235 s (5.4x), matching the 5-run numbers above.

```text
scripts/dev/put-benchmark.py --runs 5 --size-mib 8     --baseline /path/to/before --candidate /path/to/after
```

Pass `--size-mib 16` or more only when the 60 s large-upload quiet window is part
of what you want to measure; the script warns about it.
