# Changelog

## v0.8.0 (2026-12-11)

### Features
- feat(control,core,cli): run long operations as durable handles
- feat(control,fsclient,cli): replace the write trio with an upload session
- feat(control,cli): reconcile durable write operations explicitly
- feat(cli): expose durable write operations in core ops and status
- feat(control): persist and classify durable write operations
- feat(http): add write endpoints to the HTTP gateway (#64)
- feat(fs): route every fs command through the resident Core (#63)
- feat(core): open namespace mounts lazily (#62)
- feat(fs): derive the namespace root listing from configuration (#60)
- feat(fs): serve fs sync through the resident Core (#58)
- feat(core): verify protocol and configuration when attaching clients (#57)
- feat(control): make fs mutations idempotent and notify FUSE on copy (#59)
- feat(http): serve a read-only HTTP API from the resident Core (#44)
- feat(fs): serve write commands from the resident Core (#43)
- feat(fs): serve read commands from the resident Core (#42)
- feat(cache): persist directory listing cache (#41)
- feat(core): serve fs data plane from the resident Core (#39)
- feat(core): host FUSE mounts in the resident Core (#38)
- feat(core): add single-writer owner lock and resident core (#36)

### Bug fixes
- fix(control): serialize operation-handle store file reads and writes
- fix(crypt,quark,vfs): reject provider-renamed objects instead of trusting local names
- fix(control,util,vfs): fsync directories only where the platform allows it
- fix(vfs): let cache clear reclaim batches from a previously enabled cache
- fix(mount): report backend capacity through FUSE statfs
- fix(core,cli): expand folders for file-level share selection
- fix(core): observe the stability poll hook before the first stat
- fix(vfs): dedupe completed async read-cache chunk writes
- fix(control,fsclient): propagate file mtime over the Core data plane
- fix(core): bind the probe socket in the resident Core (#65)
- fix(vfs): open lazily configured mounts on named health probe
- fix(core): canonical config paths, control capabilities surface, and not-found hints (#61)
- fix(core): let lazily started Cores idle-exit again (#56)
- fix(core): report readiness when serving in the foreground (#55)
- fix(fs): route fs get through the resident Core (#54)
- fix(readcache): drain write accounting before waking WaitReadCacheWrites (#37)

### Others
- docs(changelog): add v0.8.0 migration notes (#73)
- chore(build): bump Docker Go images to 1.27.5 (#72)
- ci: bump actions/setup-go from 7.0.0 to 7.1.0 in the github-actions group across 1 directory (#66)
- perf(vfs): reduce read-path memory and gate playback window ordering (#70)
- test(read): wait for the observed rate sample before asserting split layout
- test(syncer): cover the resume helpers and summary rendering
- docs(openspec): archive add-long-operation-handles
- docs(openspec): archive add-upload-session
- docs(openspec): archive add-operation-reconciliation
- docs(openspec): archive make-vfs-mutations-recoverable
- revert: drop the sqlite local-state ledger and Gate 0 spike
- test(vfs): pin the read plan in the delete/prefetch lifecycle test
- test(syncer): assert Core client keeps optional sync write capabilities
- test(core,vfs,drivers): make load-sensitive flake tests deterministic
- docs(openspec): close Gate 0 desktop items with probe and latency evidence
- test(storage-spike): widen commit p99 budget to the Windows runner envelope
- test(storage-spike): keep the killed-owner lock test alive until probed
- test(storage-spike): verify owner lock and startup capability probe
- docs(openspec): record Gate 0 desktop platform matrix results
- test(storage-spike): run Gate 0 engine spike on the CI platform matrix
- test(control): add opt-in durable mutation crash harness
- test(vfs,core): restore package coverage floors
- refactor(cli)!: remove dead fs flags and unify command surfaces
- chore(core): add resident Core startup and cache reuse baseline (#40)

### Migration notes
- Control protocol v2 replaces the create/write/flush write trio with a resumable upload session. A client refuses to talk to a Core that speaks another protocol version, so after upgrading stop the previous resident Core (`qrypt core stop`) and restart any FUSE mounts it hosted before using the new client.
- `qrypt core endpoint`, `qrypt fs crypt-encode` and `qrypt fs crypt-decode` remain available as hidden compatibility aliases in this release and print a one-time deprecation notice; use `qrypt core status --json` and `qrypt crypt encode|decode` instead. They are removed in the next minor release.
- Every `fs` command now runs through the resident Core's namespace instead of opening the mounts inside the CLI process; the first command lazily starts a Core for that configuration.

---

## v0.7.1 (2026-11-19)

### Features
- feat(read): rewrite the read pipeline around one streaming engine — read-layer part scheduling, progressive 512 KiB publication, stateless lookahead from the consumed cursor, single-owner window waits, and one read-cache budget with a per-file pin
- feat(read): collapse the policy matrix to interactive and bulk shapes with per-mount overrides; Quark now defaults to a 2 MiB sequential window with default-on adaptive splitting, Drime to 4 MiB sequential / 16 MiB two-stream bulk, and Koofr to 4 MiB / 16 MiB two-part bulk
- feat(probe): report the resolved read plan and mark truncated measurements untrusted, add interleaved `probe ab read` comparisons, and keep the tune/verify/cache read commands
- feat(cli): 新增 offline rm 并修复读路径 idle 误判 (#27)

### Bug fixes
- fix(drive): publish first-byte timings when the clock ticks zero, so a coarse-timer platform no longer drops `first_body_us`/`first_chunk_us` before the window completes

### Others
- test: injectable clock seam and Quiesce/Flush/WaitUploadsIdle idle primitives, parameterized KDF costs for tests, per-test race timings, and race-changed/race-shard layers
- test(ci): warn on host load and retry timer-bound packages once in isolation, keeping `QRYPT_STRICT_FLAKES=1` and CI strict
- ci: gate machine-specific paths, add a history scrubber, reclaim orphaned test temp dirs and stale mounts, and run the docs gate in check-all
- ci: 在 macOS 15 上构建 darwin 发布产物 (#26)

---

## v0.7.0 (2026-11-16)

### Features
- feat(read): 统一读取策略并由消费字节驱动会话预取
- feat: read pipeline, upload scheduling, and probe tooling since v0.6.1
- feat(drivers): let a read profile keep a fixed parallel part size and a minimum window that may be split (`part_chunks`, `min_split_chunks`), and reproduce Quark's v0.6.1 read shape as its default
- feat(vfs): bound read fetches with an idle and total timeout, retry a timed-out Range GET once, and cancel timed-out prefetches silently
- feat(vfs): add read intents, driver read profiles, and bounded parallel range reads
- feat(vfs): cancel speculative prefetch on invalidation, session release, and caller cancel
- feat(vfs): skip durable read-cache writes for bulk and probe reads
- feat(cli): download directory files and sync files with four workers
- feat(probe): add an upload probe with stall/truncate/not-found fault injection
- feat(probe): add a raw driver read concurrency benchmark
- feat(probe): clear one mount's read cache so scripts can measure cold-cache load time
- feat(probe): measure a sequential read sub-range and invalidate one file's read cache
- feat(probe): inject read stalls, truncation, retryable statuses, and open delays
- feat(probe): override read fetch timeouts for one measurement
- feat(drivers): expose Quark penalized edges and download rotations in the driver snapshot
- feat(probe): add an upload concurrency and chunk-size benchmark
- feat(drivers): expose an upload profile so probes can sweep part size and part concurrency
- feat(vfs): prefetch the next read-stream window

### Bug fixes
- fix(cli): escape config paths in the probe cache tests
- fix(drive): end an abandoned direct read with the stall cancel cause, so a driver rotates away from a connection that stopped delivering instead of keeping it
- fix(drive): share one per-file in-flight budget across concurrent direct readers, counting the probe, the whole-file stream, and every part, so a concurrent copy cannot double a file's concurrency
- fix(vfs): unregister a lookahead the foreground gives up on before cancelling it, and take over a speculative load that ends in cancellation, so the read no longer returns `context.Canceled` while its own context is valid
- fix(vfs): keep a stage's explicit prefetch depth through the FUSE sequential bulk upgrade instead of falling back to the adaptive lookahead count
- fix(drive): stop counting a local bandwidth-limit wait as provider idle time, so a rate-limited mount no longer times out and replays fetches the provider already served
- fix(vfs): take a speculative window's global slot before its per-file permit, skip when either is busy, and run it on the permits taken at admission, so a queued prefetch can no longer deadlock a foreground read
- fix(vfs): honour a stage prefetch depth that is declared without a prefetch window instead of falling back to the adaptive window count
- fix(drive): apply a mount read-profile override that names only a stage suggestion or the per-file in-flight budget
- fix(drive): clamp a per-file in-flight budget to the driver's hard parallel limit instead of only clamping the stream count
- fix(drive): put a mount's read profile to work in direct reads too, so `fs get` and share fetch use the configured part size, split threshold, and in-flight budget
- fix(config): keep an explicit zero `part_chunks`/`min_split_chunks` distinct from an omitted one, so a mount can clear a driver's fixed part size or threshold
- fix(vfs): stop a stalled speculative window from gating a foreground read for tens of seconds; the read fetches its own window after a 3 s wait and cancels the lookahead
- fix(drivers): rotate a Quark connection only when the fetch was abandoned for a stall or the body was truncated, so a throttled connection is not reused forever while seeks still keep their pool
- fix(vfs): cancel only the seeking session's lookahead, and let a driver declare per-stage seek/sequential windows plus an opt-in per-file Range budget
- fix(drivers): stop aborting, penalizing, and rotating Quark downloads on slow-but-moving bodies or lifecycle cancellations; the throughput floor is gone and only real transfer failures rotate the connection
- fix(drive): keep the total-timeout kind when the provider body reports the deadline itself instead of degrading to a bare context error
- fix(vfs): confirm a suspect child with a fresh listing before reporting ENOTEMPTY, so `rmdir` right after `rm` no longer fails when the child's delayed delete finished mid-check
- fix(vfs): fail a stalled provider read with a timeout instead of blocking the mount, and bound the read probe's own waits
- fix(vfs): stop prefetch after deleting a file or closing a handle (#20)
- fix(drivers): upload Quark content hashes in lowercase and answer EOF reads correctly
- fix(crypt): give the raw driver the encrypted size so the final block decrypts
- fix(crypt): forward read capabilities and profiles from the raw driver
- fix(drivers): keep Drime, Koofr, and 123 bulk reads single-stream after measurement
- fix(drivers): hand Quark range reads to the shared read layer so a stalled CDN body hits the idle timeout instead of the five-minute fetch budget
- fix(vfs): replay a truncated Range body once in the shared read layer instead of requiring each driver to retry it
- fix(drivers): refetch a Quark download URL when a cancelled prefetch aborts the shared request
- fix(drivers): cap a Quark Range fetch at 90 seconds and rotate the download connection after a failed body read
- fix(drivers): abort a Quark body that sustains a fraction of the recent best rate and replay it on a fresh connection
- fix(crypt): report a ciphertext block that ends early as a truncated read instead of a decryption failure
- fix(drivers): bound Quark download response headers to 10 seconds and reconnect after the wait times out
- fix(drivers): skip Quark CDN edges that recently timed out or stalled
- fix(drivers): keep Quark bulk reads single-stream by default after measurement
- fix(vfs): keep caller-cancelled operations out of mount health
- fix(vfs): treat a missing upload target as permanent instead of retrying forever
- fix(vfs): bound consecutive upload retries so a stuck upload cannot loop indefinitely
- fix(sftp): classify staging errors so a missing target reports not found
- fix(koofr): give large uploads a size-derived budget and an idle-progress watchdog
- fix(webdav): let a single PUT outlive the 30-second API timeout, bounded by a size-derived budget
- fix(yun139): give upload parts a size-derived budget instead of the 60-second API timeout
- fix(vfs): count in-flight remote deletes when reporting idle

### Others
- ci: bump the github-actions group with 6 updates (#24)
- ci: 补强测试门禁并加速慢包测试 (#23)
- test(read): 消除零偏移预热用例的采样竞态
- test(drive): 放宽渐进读取超时边界用例的时间界
- test(quark): measure the part-upload throttle instead of a deadline error
- test(vfs): cover the probe read-fault, read-plan and prefetch APIs
- test(cli): ignore go-winio's process-global IOCP goroutine in the leak check
- refactor(vfs): resolve read plans once, consolidate prefetch lifetimes, and unify cache admission
- refactor(vfs): centralize read concurrency budgets in one scheduler
- refactor(drive): share the read concurrency budget with direct reads
- refactor(vfs): treat plan streams as a hint and record scheduler-granted streams
- fix(probe): tolerate provider-specific roots, blocked extensions, and evicted read events

---

## v0.6.1 (2026-11-02)

### Features
- feat(drivers): add Koofr backend (#14)
- feat(drivers): refine optional driver and share contracts
- feat(drivers): add drime backend

### Bug fixes
- fix(vfs): clear permanent upload failures and probe leftovers (#17)
- fix(mount): stop macFUSE from ejecting slow network reads

### Others
- docs(openspec): propose driver contract refinements
- docs(agents): 新增 Agents 标题与敏感信息提交约定
- docs(skills): add a qrypt-tests skill for manual test runs
- ci(contract): run only unattended-safe mounts on the nightly schedule
- ci(contract): check the mount before the suite and surface init failures
- test(vfs): tolerate duplicate prefetch in the canceled-list retry test
- docs(drivers): show interactive login in the capability matrix
- test(config): cover credential and mount store helpers

### Thanks
- @dwdcth for contributing the Koofr driver (#14)

---

## v0.6.0 (2026-10-24)

### Features
- feat(credential): add quark QR login and mount wizard
- feat(cli): manage credentials and mounts
- feat(credentials): share one session lifecycle across mounts
- feat(config): add shared credentials and parameter scopes
- feat(offline): add 115 cloud drive offline download
- feat(receive): prompt for mount and passcode when ambiguous
- feat(share): add share links and receive (转存) support
- feat(ci): implement caching and installation script for WinFsp MSI

### Bug fixes
- fix(credentials): fall back to static credentials on auth failure
- fix(credentials): force aliyun refresh and lock quarantine
- fix(credentials): reuse fresh tokens and harden session recovery
- fix(credentials): complete auth recovery and lifecycle visibility
- fix(credentials): address review findings
- fix(ci): use active Go toolchain formatter
- fix(vfs): enforce upload domain ownership
- fix(vfs): serialize namespace invalidation subscriptions
- fix(vfs): close upload, rename and delete integrity gaps

### Others
- refactor(credentials): migrate drivers to shared CredentialBinding
- refactor(credentials): add generic binding and migrate quark
- docs(openspec): propose shared credential lifecycle
- docs(agents): require gofmt after Go changes
- ci: enforce architecture from Go metadata
- ci: require shellcheck for installer checks
- docs(vfs): define upload generation ownership
- refactor(vfs): deepen upload domain
- perf(vfs): stop copying frozen staging for appends, count the rest
- test(vfs): allow slow uploads on Windows CI
- docs(openspec): add make-vfs-mutations-recoverable and align boundaries

---

## v0.5.6 (2026-10-22)

### Features
- feat(tests): 添加离线命令和读取缓存的单元测试
- feat(cli): 补全中文本地化
- feat: 本地化 CLI 并重构文档、schema 与脚本结构

### Bug fixes
- fix(release): 修正 changelog 生成丢条目与漏分类
- fix(ci): install WinFsp from the upstream MSI, not the Chocolatey feed

### Others
- test(syncer): 补充哈希比较测试以通过 nightly 覆盖率门禁

---

## v0.5.5 (2026-10-19)

### Features
- feat(install): 装最新版、Windows PATH 与占用替换
- feat(cli): 新增 qrypt upgrade 与安装/卸载（含 Windows）
- feat(cli): 分层帮助体系与命令自描述

### Bug fixes
- fix(quark): 分片响应缺少 ETag 不再当作成功
- fix(ci): 契约测试失败不再被吞掉；webdav 读取 404 归类为未找到
- fix(ci): keep pinned-root abort test from failing Windows cleanup
- fix(mount): recover a mount point left stale by a killed process
- fix(ci): 使用配置文件端点与 probe 命令更新契约测试流程

### Others
- test(core): 去重用例失败时打印去重视角
- test(task): 修复 DismissTask 用例的竞态 flaky
- test: 修复两个竞态导致的 flaky 测试
- ci(contract): 失败时打印配置里的 mount 清单（仅 name/type/test_enabled，不含凭证）
- chore(openspec): 归档 fix-install-rerun-and-windows-path
- test(uninstall): 仅在非 Windows 运行 Unix 布局的卸载测试
- docs(skill): 更新驱动迁移指南中的 probe 命令与诊断流程
- refactor(cli): separate local debug probe and task control services
- docs(skill): consolidate driver migration guidance

---

## v0.5.3 (2026-10-16)

### Features
- feat(fs): flatten 123pan directory size and render dash in listings
- feat(drivers): add 123pan driver and harden upload staging

### Bug fixes
- fix(mount): handle Finder metadata at namespace root

---

## v0.5.2 (2026-10-15)

### Features
- feat(scripts): sync selected contract config to repository secret
- feat(task): 可见性独立成轴，app 默认列表按可见性过滤
- feat(task): Internal 归属落地，挂载记账任务来源改为 internal
- feat(scripts): test-layers 新增 changed 层，pre-commit 按改动路径选包
- feat(observability): make reads, logs and counters usable signals
- feat(core): run batch moves concurrently and report the batch type
- feat(core): support multi-item batch move tasks
- feat(scripts): support ABI=arm64 fast AAR builds for dev iteration

### Bug fixes
- fix(drive): stop delivering bytes after bandwidth cancellation
- fix(sftp): use protocol paths in session expiry tests
- fix(ci): update analyzers for Go 1.27 export format
- fix(sftp): defer session expiry and prevent retry overflow
- fix(vfs): pull staged uploads with bounded scheduling
- fix(vfs): format delayed delete state constructor
- fix(ci): make FUSE3 default and validate Windows release artifacts
- fix(vfs): 清理 pending 改名后残留的旧条目缓存
- fix(test,task): review 收口——测试时序确定化与 legacy phase 归一
- fix(test): 修掉两处赌调度的时序断言
- fix(vfs): stopVFS 同步关闭 VFS，不再让 TempDir 清理撞上异步关闭
- fix(vfs): wait for a stable retry state in the replace-upload test
- fix(logging): keep borrowed sinks open when replacing the logger
- fix(crypt): stop leaking backend names through Rename and Move
- fix(core): keep stream task and item state consistent at terminality
- fix(vfs): move the backend object when renaming a pending path
- fix(control): drop the dead events initializer
- fix(vfs): commit the backend-reported rename identity
- fix(drivers): report the renamed or moved entry at its new location
- fix(vfs): carry pending uploads through a directory rename
- fix(vfs): drop the committed view entry of a superseded upload
- fix(vfs): reschedule a renamed pending upload under its new path
- fix(core): use runtime tmp dir for direct driver copy buffers and refresh cache after delete
- fix(deps): bump golang.org/x/crypto to v0.56.0 (GO-2026-6354/6355)
- fix(ci): accept any go1.27.x patch in local ci-check
- fix(git): read pushed refs from pre-push stdin, not argv
- fix(test): de-flake nightly race/regression gates
- fix(ci): accept short base32 backend names in the Windows mount smoke
- fix(mount): pin WinFsp ownership to the mounting user so writes work
- fix(mount): let WinFsp create the mount point directory itself
- fix(test): de-flake mobile task state waits on slow Windows runners
- fix(ci): unblock red GitHub Actions checks
- fix(core): recover upload stream tasks stuck in non-terminal states

### Others
- chore(deps): bump Go toolchain to 1.27.2 and refresh x/ deps
- test(vfs): 稳定 ResumePending 重试状态断言，修复 Windows CI 抖动
- refactor(view): 延迟删除域状态更名 DelayedDeleteState
- refactor(vfs): 失效语义拆词，InvalidatePath 更名 PublishStalePath
- docs(mobile): 挂载记账任务来源措辞回归 internal scope
- docs(domain): 词汇表提取 VFS 域名词，失效拆成三义
- refactor(task): Phase 独立展示词汇，阶段标签不再复用 State 串
- refactor(task): Item 概念收敛，追踪面更名并拆出条目级握手状态
- refactor(task): 幂等命名收敛，Go 侧统一 IdempotencyKey
- perf(test): 并行化 pkg/vfs、pkg/core、pkg/crypt 的测试
- chore(scripts): 新增测试并行度维护脚本
- refactor(core): extract thumbnail service
- refactor(mobile): route task contracts through core
- refactor(core): extract local file stability service
- refactor(mobile): route media through core contracts
- refactor(architecture): establish mobile core boundary
- docs(readcache): 归档按读运行区分复用的淘汰策略文档
- perf(readcache): 按读运行区分缓存复用并重构淘汰策略
- test(ci): reclaim the local temp a completed test run leaves behind
- perf(ci): trim local gate runtime and fix upload pause contract
- docs(openspec): archive the log sink probe portability fix
- test(logging): make the file-sink release probe portable
- test(crypt): pin the read cost of an encrypted upload
- perf(vfs): reuse a frozen staging generation until an upload starts
- perf(upload): reduce upload read amplification in crypt and staging
- docs(openspec): archive the logger sink ownership fix
- docs(openspec): archive the crypt wrapper name fix
- docs(openspec): archive the stream task consistency fix
- docs(openspec): archive the observability changes
- docs(openspec): archive the pending-rename backend-object change
- docs(openspec): archive the upload dead-code removal
- docs(openspec): archive the staging boundary change
- test(vfs): pin the staging boundaries left open by the dead-code removal
- refactor(vfs): delete unreachable upload-path code and forwarding layers
- docs(openspec): archive the task type descriptor change
- refactor(task): declare a task type's policy in one table
- docs(openspec): archive the mobile upload task observer change
- docs(openspec): archive the rename identity change
- docs(openspec): align the shadow convergence rules with the implementation
- docs(openspec): capture the rename identity change
- refactor(drive): return the resulting entry from rename/move
- chore(git): ignore the local debug journal
- chore(openspec): add omp workflow skills and commands
- fix: persist and observe resumable upload progress
- refactor(task): simplify task API
- docs(openspec): archive simplify-upload-pipeline change with upload-pipeline spec
- refactor(upload): simplify upload pipeline
- chore(git): add pre-commit/pre-push hooks running local CI checks
- test(core): assert waiting_input staging tasks are dismissible

---

## v0.5.0 (2026-08-27)

### Features
- feat(vfs): mount contract, consumer capabilities, and dynamic mounts
- feat(mount): 用平台挂载选项替代苹果元数据模拟
- feat(sftp): 支持断线自动重连与修复分段上传结果不清空的问题
- feat(drivers): 新增 SFTP 驱动支持密码和私钥认证

### Bug fixes
- fix(windows): sftp mock rename IDs and xfer benchmark read_bps
- fix(build): statically link linux binaries so release tarballs run on any distro
- fix(build): netgo DNS + static libfuse3 link in static glibc builds; glibc dlopen SIGFPEs from a static binary
- fix(test): windows-robust fixture reads and reader cleanup for coverage tests
- fix(windows): last three windows CI failures
- fix(windows): close remaining windows gaps in core logs, control client, sftp, journal
- fix(windows): port remaining packages to Windows paths and clock
- fix(vfs): keep virtual paths slash-based on Windows
- fix(test): escape Windows paths in test TOML configs via shared util.TOMLPath
- fix(mobile): make test configs Windows-safe (TOML escaping, log-dir lock)
- fix(sftp): 超时仅关闭无响应连接，上传加超时保护
- fix(sftp): 修复读操作超时与EOF处理，删除失败回滚并重试
- fix(sftp): 列目录断连后自动重连并重试

### Others
- test(vfs): coverage for namespace/runtime surfaces, restore release coverage floor
- test(crypt): rclone compat golden fixtures and interop tests, empty-password key path
- cli: typed runtime seam, role interfaces, shared flag helper
- refactor(vfs): narrow adapter surface and drop redundant wrappers
- chore(vfs): drop unused uploadSnapshotState alias after debug runtime slim-down
- refactor(vfs): narrow staging and debug adapters
- chore(ci): fix staticcheck and gofmt findings
- refactor(vfs): remove dead aliases left by the view-domain split
- refactor(vfs): split layer domains; rework upload session; add windows ci
- test(sftp): 断言清理阶段错误并修复断点续传恢复标记
- test: 使用 b.Loop 替代固定迭代计数器
- test: 添加模糊测试用例并更新夜间模糊测试脚本
- ci: 缓存 CI 工具并矩阵化测试任务
- test(media): 使用 b.Loop 与 limits 常量优化 MP4 测试基准
- docs(drivers): 支持 189 网盘账号密码登录与 alternate 必填参数文档生成

---

## v0.4.0 (2026-08-24)

### Features
- feat(ci): 添加本地 CI 检查脚本以复现 CI 检查流程
- feat(core): 支持可配置的读取分块大小并用于大文件分块读取
- feat(vfs): scope sequential read tracking per open-file session
- feat(fuse): invalidate kernel path caches after async uploads
- feat(read): add seek test pattern with concurrent scenario support
- feat(vfs/read): add sequential read detection and adaptive prefetch
- feat(vfs): add mounted read test with cache mode support
- feat(vfs): add batch upload/move tests and target index cache
- feat(control): report build version on /v1/health
- feat(logging): render log timestamps with an explicit UTC offset
- feat(control): expose /v1/tasks debug endpoint with recovery linkage
- feat(core): recover staging uploads and retry direct uploads in place
- feat(upload): direct-upload integrity checks, read-cache seeding, raw reads
- feat(drivers): scopedfs — platform-authorized directory as a qrypt drive
- feat(upload): direct source-upload stream tasks with restart recovery
- feat(drivers): server-side Copy for onedrive, aliyundrive, baidunetdisk,   p115, p115open, p189
- feat(drivers): server-side Copy for webdav, s3, quark
- feat(drivecopy): route same-driver copies through provider-side Copy
- feat(vfs): add streaming ReadStream for bounded-memory downloads
- feat(config): default log_file/error_file to <storage.log_dir>/qrypt*.log
- feat(cache): disable read cache with max_size=0, default 2G
- feat(drive): stable error sentinels across driver and task boundaries
- feat(drivers): add internal/util/httpclient and unify request plumbing
- feat(drive): fault injection toolkit on FakeDriver
- feat(drive,core): unify error taxonomy with permission/persistence categories
- feat(drive,control,cli): driver behavioral contract suite
- feat(cli): add --compare strategy to fs check and fs sync
- feat(cli): fs sync --resume continues interrupted sessions
- feat(drivers,cli): content-hash verification for sync/check
- feat(cli): fs sync one-way tree synchronization
- feat(control): unify fs/resume specs into the test-spec registry
- feat(control): unified test-run envelope and capability-matrix scheduler
- feat(control): shared test fixture and multipart driver test
- feat(cli): add fs check with non-download hash verification
- feat(cli): add qrypt config path; drop per-command config path prints
- feat(cli): add fs df/du/find, --bwlimit flags and human-readable sizes
- feat(cli): add fs crypt-encode/crypt-decode for backend filename comparison
- feat(cli): add layered exit codes, copy dry-run, journal replay/prune, jsonl streaming

### Bug fixes
- fix(vfs): defer upload scheduling until Start
- fix(vfs): sweep unreferenced staging files while running
- fix(mount): enable auto_xattr on Darwin for macOS 26.6.1 Finder copies
- fix(core): apply De Morgan's law to satisfy QF1001 in random access check
- fix(vfs): path-lock lifecycle, overlay index, concurrent close
- fix(vfs): unify listing order — dirs first, case-insensitive names
- fix(ci): remove dead compat shims, update golangci stutter exclusions
- fix(vfs): complete teardown in TestDomainCloseStopsScheduledTimers
- fix(vfs): de-flake TestDomainCloseStopsScheduledTimers arming check
- fix(cli): attempt FUSE unmount on every exit path, not just signals
- fix(cli): test NTP gate lost to EffectiveNTPEnabled override
- fix(cli): keep tests off NTP DNS to stop goleak flakes
- fix(ci): regenerate config docs from schema, harden test cache teardown
- fix(mobile): tie API contexts to the session lifecycle
- fix(drivers): unify redaction on util.Snippet, audit remaining leak sites
- fix(mount): skip volname option on Linux
- fix(config): reject NaN in ParseSize
- fix(config): stop shadowing the builtin max in fuzz test
- fix(drivers): mask raw response bodies in error strings
- fix(crypt): segment long encrypted filenames instead of panicking
- fix(timeutil): make NTP sync loop interruptible and drained on stop
- fix(vfs): make Start idempotent with lifecycle tests
- fix(drivers): classify not-found and respect ctx in 5 drivers
- fix(vfs): blocking upload-queue enqueue leaks on shutdown
- fix(quark): strip OSS signature from upload-part debug log
- fix(core,vfs,control): stop background workers on shutdown
- fix(drivers): classify not-found errors with vfs.ErrNotFound
- fix(cli): sync review findings — hash error handling, vfs mtime, delete race, ok/exit parity, journal writes
- fix(cli): fs sync waits for uploads without a deadline
- fix(task): never cancel a succeeded upload when dismissing its task
- fix(vfs): journal prune no longer resurrects finished uploads
- fix(mobile): partial upload config merge, dangling upload tasks, session core race
- fix(cli): df json keeps failing mounts, du on single files, find canonical paths

### Others
- refactor(drivers): 统一不可重试客户端状态判断到 httputil 辅助函数
- fix: 分块读取大型 MP4 元数据以免超出单次读取限制
- ci: 升级 golangci-lint 到 v2.13.1 并精简版本固定文档
- test: 在 testRuntimeLayout 中设置 RootDir 为 storage 子目录
- perf: 将读取缓存块大小调整为 512 KiB 并优化大文件下载
- test: 改用 b.Loop 编写 fetch 基准测试
- revert: 撤销有问题的 mobile 接口变更
- perf: tune hot chunk retention
- test: adapt read windows to tuned chunk settings
- perf: tune adaptive remote video reads
- feat: improve mobile read pipeline
- build: upgrade project to Go 1.27
- perf(read): cut seek latency via CDN warmup and merged chunk reads
- style(vfs): apply gofmt to visibility_overlay.go
- docs(scripts): generate full-config [mount] section from mountOptionsConfig
- refactor(config): group mount options under [mount] table
- refactor(media): resolve chunk offset rewrite via metadata-only fixed point
- chore(third_party): apply modern gofmt to cgofuse
- docs(scripts): describe work_dir derivation and QRYPT_HOME in config docs
- refactor(vfs): retire superseded staging generations at schedule time
- refactor(contracttest): improve read test cleanup and add retry helper
- refactor(contracttest): improve read test cleanup and data output
- docs(debug): add mount-debug-test.sh usage guide
- style(vfs): gofmt alignment and modernize test loops
- ci: pin Go 1.26.6 toolchain and fix dist ldflags package path
- perf(vfs): allocation-free virtual path parent traversal
- perf(core): parallel mount init, async statfs, fast mount ready
- Handle busy debug server without failing core open
- refactor(api): lift internal packages to pkg, split CLI subcommands
- ci: migrate to golangci-lint v2 and fix lint failures
- refactor(vfs): layered VFS with domain packages + transaction model
- test(speed): cut ~13s from yun139, vfs, and core test suites
- perf(vfs): shard view entries, sync.Map path locks, O(1) pending lookup
- test(drivers): include server_side_copy in localfs capability contract
- refactor(internal): rebalance internal package layering
- test(vfs): verify disabled read cache keeps the full file lifecycle
- docs(faq): add TL;DR to write-amplification section
- docs(faq): explain cross-drive copy write amplification
- test(vfs): assert blocked-enqueue shutdown semantics, fix listing docs
- refactor(vfs): split listing domain, rename debug, harden domain close
- refactor(vfs): move construction/teardown into domain states, document ownership
- refactor(vfs): split namespace routes and group domain state
- refactor: drop Upload prefix from uploadsession exports
- refactor(drivers): promote shared driver util to internal/util
- ci: enforce architecture boundaries with scripts/check-arch.sh
- refactor(drivers): centralize HTTP error redaction in util.HTTPError
- ci: pin govulncheck and all GitHub Actions for reproducibility
- ci: single source of truth for test package lists
- ci: fail the build when generated user docs are stale
- test(drive): local contract matrix for every driver + fake ResolvePath fix
- refactor(control): split driver_benchmark.go into five files
- ci: add PR-stage coverage snapshot to CI summary
- ci(contract): write mounts output via GITHUB_OUTPUT
- ci(contract): use repository variable for mount matrix, not a secret
- refactor(control): split server_handlers.go by debug domain
- ci: nightly quality gates and contract-test workflow
- test(core): cross-layer error taxonomy contract
- test(vfs): three-generation visibility and delete-retry-vs-restore
- ci(fuzz): nightly fuzz runner with corpus preservation
- ci(coverage): enforce per-package coverage floors
- test(sync): session lifecycle round-trip and TTL pruning
- docs(vfs): pin Namespace.Start propagation semantics
- ci(scripts): per-package timing report and coverage baseline script
- test(fuzz): property fuzzers for paths, parsers and error taxonomy
- test(sync): dry-run produces no remote mutation
- test(vfs): state-machine coverage for the five reliability gaps
- ci(scripts): warn when a test layer exceeds 20s
- refactor(control): narrow smoke/resume helpers to any + capability asserts
- test(vfs): real resume-once coverage and context ownership test
- ci(scripts): add integration layer and per-layer timing to test-layers
- refactor(core): export BuiltFileSystem, narrow walkTaskTree to Reader
- refactor(vfs): split lifecycle and cache control out of FileSystem
- refactor(sync): extract fs sync into a standalone domain package
- ci: add layered test entry script
- test: add in-memory FakeDriver, adopt it in VFS/core tests
- test(cli): isolate tests from the real home directory
- refactor(vfs): name optional capability interfaces, drop anonymous assertions
- test(vfs): drain upload worker with waitNoPending in SetModTime test
- ci: add golangci-lint and govulncheck gates
- refactor(drivers): split remaining oversized driver files
- refactor: split oversized files by responsibility
- refactor(drive,vfs): fix driver→vfs dependency inversion on ErrNotFound
- style: staticcheck cleanup — dead code, simplifications, deprecations
- test: add goleak goroutine-leak verification to core packages
- test(cli): cover config show secret redaction
- test(vfs): fix TestSetModTimeAppliesToUpload staging cleanup race
- ci: enforce gofmt and extend race coverage to CLI/core/mobile/crypt/task
- style: gofmt the seven unformatted files

---

## v0.3.0 (2026-08-03)

### 新驱动
- **115_open**:新增 115 云盘开放平台驱动,使用官方 Bearer token 认证(`refresh_token` + `access_token`),过期自动刷新并持久化,支持秒传、分片上传/断点续传、全局限速。相比 cookie 版 `115` 无需维护过期 cookie。token 获取方式见 [支持驱动](docs/for-user/support-drivers.md)。

### 稳定性
- 凭据状态回退:所有持久化凭据的驱动(115/115_open/quark/189/aliyundrive/baidunetdisk/yun139)在状态文件(如 `115_cookie.json`)过期失效时,自动回退到配置文件中的凭据,只有两者都失效才报错;回退成功后自动更新状态文件。
- 移动端/嵌入式 API 的 deadline 语义统一(`timeout` → `deadline`)。

### 性能
- VFS 运行时重构:单体内核拆分为运行时组件,提取独立 UploadService。
- 削减每操作 CPU:活动操作 map+mutex 换成无锁环形槽、O(1) 待处理查找、分片读缓存锁、日志级别前置检查等(均有 benchmark 支撑)。
- 任务系统:只持久化重要状态变更、降低云进度轮询频率。

### 新功能
- 跨挂载移动任务(move task,copy+delete)。
- 缩略图缓存(优先级感知读槽)。
- MP4 probe 与 fast-start 重写包,虚拟文件 API。
- 移动端桥接:任务列表/取消/重试、StorageUsage、ClearReadCache、Mounts、ReadAtInto、WriteFile、StatJSON 等。
- CLI `fs list --remote-names`,Entry 增加 CreatedAt/UpdatedAt。

### 调试与观测
- TCP debug 端点与 debug 配置段,debug reset。
- 读内存调试 API(热块、写队列),进程 RSS 上报。
- debug 事件中敏感 URL 脱敏。

### 文档
- 支持驱动文档生成器修复:onedrive/onedrive_app/115_open 重新纳入生成,补齐参数示例。
