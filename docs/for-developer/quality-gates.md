# 质量门禁（CI Workflows）

qrypt 用五个 GitHub Actions workflow 组成质量体系：每 PR 的快速检查、
每夜的读路径与全量门禁、真实网盘 contract 套件，以及 tag 触发的发布。本地开发时
对应的脚本见文末。

## Workflow 总览

| Workflow | 触发 | 内容 | 状态徽章 |
| --- | --- | --- | --- |
| `CI` (ci.yaml) | PR / push main | vet、staticcheck、golangci-lint、govulncheck、gofmt、**repo hygiene**（`go mod tidy -diff`、actionlint、shellcheck、空白/冲突标记）、`go test ./...`、VFS 稳定性 ×3、localfs smoke、race（PR 只跑 diff 可达包的 `race-changed`，push main 跑全量 `race`）、**PR coverage 快照**、**Windows 编译+单测门禁**、**PR 标题校验**；push main 时先由 `detect` 判断能否复用 PR 的 CI（见下） | README |
| `Contract Tests` (contract.yaml) | 手动 dispatch 或 nightly cron | 对每个启用的 mount 跑真实网盘 contract 套件（auth/contract/crud/fs/instantupload/resume/multipart），`test_enabled = true` 的 mount 才可测；nightly 只跑 `CONTRACT_NIGHTLY_MOUNTS_JSON` 里的无人值守子集 | README |
| `Nightly Quality Gates` (nightly.yaml) | 每天 18:00 UTC | **fuzz**（每 fuzzer 30s，失败上传 corpus artifact）、**coverage 硬性 floor gate**、全量 race（backstop）、**拆成 4 个 `race-shard` 并行跑**、全量测试、**Windows 真实挂载冒烟**（WinFsp） | README |
| `Read Gates` (read-gates.yaml) | PR / nightly cron | **读路径确定性门禁**：自适应前台分片、lookahead 去重、范围重试/截断重放，全部跑在 `pkg/testsupport/simread` 模拟 provider 上（无网络、无凭证）；真实网盘持续读探测只在配置了可选 secret 时运行，缺失时跳过而非失败 | —（未挂徽章） |
| `Release` (release.yaml) | push `v*` tag / 手动 dispatch | `verify` 校验 tag 在 main 上且对应 tree 的 CI 已全绿，然后生成 changelog PR、构建 linux/windows/darwin 产物、跑 Windows 发布包挂载冒烟并发布 | README |

## 合并后复用 PR 检查（ci.yaml `detect`）

squash merge 产生新提交，但 tree 与 PR head 逐字节相同。push 到 main 时
`detect` job 查刚合入该提交的 merged PR，比较 `HEAD^{tree}` 与 PR head 的
tree，并要求 PR head 上的 `Check (static)`、`Check (fast)`、`Check (race)`、
`Check (stability)`、`Test (windows)`、`PR title` 六个检查全部 success；
满足才输出 `reuse=true`，`check` 矩阵与 `test-windows` 跳过。任何不确定
（没有已合并 PR、tree 不同、检查红或缺失、API 出错）都输出 `reuse=false`，
fail-open 照常跑全量。

`detect` 只在 push main 时运行，PR 上它被跳过；因此依赖它的 job 用
`!cancelled() && needs.detect.outputs.reuse != 'true'` 而不是裸表达式——
裸表达式会被 GitHub 补上隐式 `success()`，在 `detect` 被跳过或失败时把
整个 CI 静默跳过。concurrency 也只在 PR 上 `cancel-in-progress: true`：
main 的运行不再互相取消，因为被取消的 `check` 会让发布 gate 拒绝发布。

## 发布（release.yaml）

发布 job 全部在 `release.yaml`，触发方式是 push `v*` tag 或
`gh workflow run release.yaml -f version=vX.Y.Z`（concurrency 按 ref 串行、
不取消）。所有构建 job 都 `needs: [verify]`，`verify` 是最严格的一道门：

- tag 必须存在，且它的提交可以从 `origin/main` 到达；
- 该提交自身的必需检查全绿；若自身的检查并非全绿（合并后被跳过的矩阵
  记成 skipped，或该提交根本没有 check-runs），则退一步要求：它是某个已
  合并 PR 的 merge commit，PR head 的 tree 与它完全相同，且 PR head 的
  六个检查全部 success。`PR title` 只在 PR 上运行，所以前一条允许它在
  非 PR head 提交上为 skipped，后一条要求 success；
- 不满足时 `verify` 失败并打印恢复提示，后续 job 全部跳过，避免把未经
  完整 CI 的 tree 发布出去。

发布通过后，`update-changelog` 先检查 tag 的 `CHANGELOG.md`；缺少该版本
记录时，它会在 `changelog/<version>` 分支上生成提交并创建 PR，不再直接
push `main`。随后 `dist-linux-windows`（linux amd64/arm64 走 Docker、
windows amd64/arm64 交叉编译）、`dist-darwin`（macos-15，amd64+arm64）打包，
`windows-release-smoke` 用真实 WinFsp 跑发布包挂载冒烟，最后由 `release`
用 goreleaser 发布并补充 contributor 致谢。

所有 job 都设置了 `timeout-minutes`，避免测试挂死时长时间占用 runner。
依赖更新交给 Dependabot（`.github/dependabot.yml`）：GitHub Actions 每周
全量分组、gomod 每周只把 minor/patch 分组（major 单独提 PR），提交前缀分别是
`ci` 和 `chore`，满足 PR 标题校验。

## 手动触发

```bash
# Contract Tests：指定 mount（逗号分隔），覆盖 repository variable
gh workflow run "Contract Tests" -f mounts=yun139,115

# Contract Tests：不带输入 = 跑 CONTRACT_MOUNTS_JSON 里的全部 mount
gh workflow run "Contract Tests"

# Nightly Quality Gates（fuzz + coverage gate + race + all）
gh workflow run "Nightly Quality Gates"

# Read Gates（读路径确定性门禁；配置了真实网盘 secret 时额外跑持续读探测）
gh workflow run "Read Gates"

# Release：重跑失败的发布（tag 已存在；verify 会重新校验它仍指向已绿的提交）
gh workflow run release.yaml -f version=vX.Y.Z
```

正式发布优先 push `v*` tag，由 `release.yaml` 的 `verify` 把关；dispatch 只是
tag 已存在时的重试/恢复入口，不会绕过 `verify`。

nightly cron 只跑 `CONTRACT_NIGHTLY_MOUNTS_JSON` 里的子集。定时任务是无人值守的，
只能放凭证在两次运行之间仍然有效的 mount：quark 这类 provider 的凭证只存在于
运行期轮换的会话状态里，而每次 CI 都是全新 runner、只能使用配置里的静态 cookie，
该 cookie 几天内就会过期，之后每次定时任务都会以 `mount "X" not found` 失败
（`/v1/health` 仍返回 OK，因为失败的 mount 在启动时就被跳过了）。这类 mount
请手动 dispatch，并在跑之前先按下面的步骤重建 secret。

## 读路径门禁（read-gates.yaml）

`Read Gates` 守住读取路径上两个反直觉的行为，两者都通过
`pkg/testsupport/simread` 的确定性模拟 provider 验证：不碰网络、不需要凭证，
也不会因为机器快慢而抖动。

- **自适应前台分片默认开启**：单连接模拟 150 KiB/s 时，第一个窗口按单流测量
  （约 300 KiB/s，低于 350 KiB/s 的进入阈值），下一个窗口切为 4 路范围并发，
  聚合吞吐达到单流的 1.5 倍以上（本机实测约 3.4 倍、峰值 4 路并发）。
  `pkg/vfs/read/simread_split_test.go` 直接使用生产默认阈值与默认 ReadPolicy，
  不改任何测试开关，因此默认值本身被钉住。
- **lookahead 不重复抓取在途窗口的尾部**：窗口 4..6 仍在途时，下一次 lookahead
  调度必须跳过已被覆盖的 chunk，落点为 7/9/11；模拟 provider 的 Range 请求日志
  按字节做「无空隙、无重叠、恰好铺满」断言，即 chunk 4..12 各被抓取一次
  （对应 ce70c14 的 `windowCoverage` 修复）。
- **重试与截断重放可复现**：同一份脚本化故障（503 → 429 → 截断 body → 重放）
  连跑两遍，请求序列（offset/size/attempt/status/truncated/delivered）与交付
  字节完全一致。

模拟 provider 包住真实驱动（测试里是临时目录上的 localfs），按
`Config.TimeScale` 把模拟时间压缩成真实时间：150 KiB/s、open 延迟、TTFB 和中途
stall 都按配置的模拟值发生，只有 `模拟时长 / TimeScale` 才是真实 sleep 时长。
确定性用例的时序来自 sim/replay 的时间缩放，因此生产超时逻辑无需为测试改动；
测试保持快的方式是缩放模拟 provider，而不是缩短真实 deadline。例如
`TestSimAdaptiveForegroundSplitUnderBandwidth` 在 TimeScale 2 下约 3 秒跑完，
生产侧的 350 KiB/s 进入阈值和 900 KiB/s 退出阈值保持原值。

workflow 有三个 job：

- `setup`：只把可选的 secret/variable 转成布尔 `enabled` 输出，值本身不打印、
  不导出；secret 无法用在 job 级 `if` 里，所以需要这一步中转。
- `hermetic`（PR + nightly）：运行 `scripts/ci/read-gate.sh`；纯 Go，不需要 FUSE
  头文件，是合并前必须为绿的检查。
- `real-cloud`（手动 / nightly，可选）：仅当 secret `READ_GATE_CONFIG_TOML_B64`
  与 repository variable `READ_GATE_MOUNT` 都存在且当前不是 PR 时运行，通过
  `scripts/dev/debug-mount.sh ... read` 对真实挂载做一次持续顺序读探测；两者缺失
  时 job 被跳过而不是失败，因此无凭证的贡献者和维护者不会看到红灯。

本地等价命令：

```bash
# 只跑确定性读路径门禁（与 workflow 的 hermetic job 相同，秒级完成）
scripts/ci/read-gate.sh

# 有真实 mount 时运行同一个持续读探测；`--` 之后原样传给 probe test read
scripts/ci/read-gate.sh --real-cloud <mount> --config ./qrypt.toml -- \
  --size 64m --block-size 1m --samples 2 --cache-mode cold
```

## Coverage 门禁

- **nightly 硬性 gate**（`scripts/ci/check-coverage.sh`）：六包低于 floor 即失败
  （vfs 81 / core 75 / drive 69 / sync 82 / config 83 / crypt 79）。floor 取
  “引入时的实测值 - 1 点”，但覆盖率并非完全可复现（同一 commit 在两次 nightly
  中测得 vfs 81.0% / 80.9%），所以低于 floor 但不超过 0.2 个点的测量噪声只打印
  提示、不判失败；真实退化（例如 78.4%）仍会被抓住。提高 floor 是刻意行为：
  先 `-print` 重新测量，再改 `FLOOR` map 并在提交里说明。当前 drive / config /
  crypt 的实测值明显高于 floor，可在后续 PR 中收紧（最近一次本机测量见
  `check-coverage.sh` 头部注释）。
- **PR 快照**（`scripts/ci/report-coverage.sh`，ci.yaml 中仅 PR 运行）：
  非阻塞，把六包覆盖率和"本 PR 有变更"的包写进 PR summary，便于在
  合并前观察趋势。`pkg/syncer` 用 `-coverpkg` 对 CLI 集成测试口径
  （单包 ~15% 是假象）。

## Contract 矩阵（两层）

1. **本地（每 PR，零凭证）**：`pkg/drive/contract_matrix_test.go` 用
   `drive.FakeDriver` 统一检查 capability 声明与行为一致、unsupported
   分类、列表稳定性、`RunBehaviorChecks`、debug snapshot 无凭证；
   能力集合本身被 pin，新增能力必须显式。
2. **真实 provider（nightly 子集 / 手动全量）**：Contract Tests workflow 按
   mount 并行跑，每个 job 启动一个共享 mount 服务器（socket 由配置自动解析），
   `test_enabled = true` 的 mount 通过 `qrypt probe test` 入口执行。启用前会先查
   `/v1/mounts/health`，确认该 mount 真的在服务端注册成功；缺失时重启一次，
   仍缺失则按初始化失败报错，并从运行时错误日志里带出原因。

## 仓库卫生门禁

`scripts/ci/check-hygiene.sh` 在 `CI` 的 `static` 任务和 `check-all.sh` 中运行，
不依赖 Go 构建，覆盖四类容易漏掉的问题：

- `go mod tidy -diff`：`go.mod`/`go.sum` 未整理时失败（只报告 diff，不改文件）。
- actionlint：校验 `.github/workflows/*.yaml|*.yml` 的语法与表达式，包括对本地
  composite action 的引用。
- ShellCheck：按 `tools.go` 固定的版本校验 `scripts/ci/*.sh` 与 `.githooks/*`
  （`scripts/install/*.sh` 由 `check-install.sh` 负责，作用域不重叠）。
- 空白与冲突标记：CI 用 `QRYPT_DIFF_BASE` 限定本次改动范围跑
  `git diff --check`，并显式扫描新增行里的 `<<<<<<<`/`=======`/`>>>>>>>`；
  浅克隆取不到 base 时会告警并退化为只检查未提交改动。

## 配置项

- `CONTRACT_CONFIG_TOML_B64`（secret）：Contract Tests 使用的
  `qrypt.toml` 的 base64。内容含真实凭证，只进 secret，绝不进日志。
- `READ_GATE_CONFIG_TOML_B64`（secret，可选）：Read Gates 真实网盘持续读探测
  使用的 `qrypt.toml` 的 base64；未配置时 `real-cloud` job 自动跳过。
- `READ_GATE_MOUNT`（repository **variable**，可选）：上述配置里要探测的 mount
  名称；与 secret 同时存在才会运行 `real-cloud`。
- `CONTRACT_MOUNTS_JSON`（repository **variable**）：默认跑 contract 的
  mount 列表（JSON 数组）。**必须用 variable 而不是 secret**：GitHub
  会把含 secret 的 job output 脱敏为 `***`，导致
  `fromJson("***")` 展开失败、matrix job 不创建。
  同步本机配置：`gh variable set CONTRACT_MOUNTS_JSON --body '["yun139","115"]'`。
  这个列表同时决定 secret 里保留哪些 mount，所以手动 dispatch 用到的 mount
  必须一直在里面。
- `CONTRACT_NIGHTLY_MOUNTS_JSON`（repository **variable**）：nightly cron
  实际执行的子集，必须是 `CONTRACT_MOUNTS_JSON` 的子集（否则 setup job 直接
  报错）。只放无人值守安全的 mount，目前是
  `gh variable set CONTRACT_NIGHTLY_MOUNTS_JSON --body '["jianguoyun"]'`。
  没列进去的 mount 会被跳过，setup 日志会打印被排除的清单，避免新增 mount
  悄悄漏跑。

从本地配置更新 contract secret（需要 Go 和已登录且有仓库 secrets 写权限的 `gh`）：

```bash
# 先读取仓库 variable 并检查选择，不写入 secret
bash scripts/dev/sync-contract-config.sh --dry-run
# 默认读取当前目录 ./qrypt.toml，更新当前仓库 secret
bash scripts/dev/sync-contract-config.sh
# 可显式指定配置和目标仓库
bash scripts/dev/sync-contract-config.sh --config ./qrypt.toml --repo OWNER/REPO
```

脚本按 variable 中的 mount `name` 精确筛选，保留全局设置和选中 mount 的完整配置
（包括 params、加密设置），顺序与 variable 一致。缺失、重复或未设置
`test_enabled = true` 的 mount 会使更新失败。若全局 `upload.default_mount`
不在选择中，会移除它及 `default_path`，保留其他上传设置。
base64 内容仅通过标准输入传给 `gh secret set CONTRACT_CONFIG_TOML_B64`，
不打印配置、不创建明文或 base64 临时文件，也不修改本地配置或仓库 variable。

## Fuzz 与 corpus

- nightly fuzz 失败时 `**/testdata/fuzz/**` 上传为 `fuzz-corpus`
  artifact；按 [fuzz-corpus.md](fuzz-corpus.md) 下载并提交最小复现样本，
  之后每次 `go test ./...` 自动回归。
- 已保留样本：`pkg/crypt`（EME 分段 panic）、`pkg/config`
  （ParseSize NaN）。

## Windows 验证

发布产物含 windows/amd64 与 windows/arm64，但平台代码（`*_windows.go`、
纯 Go nocgo 宿主 `host_nocgo_windows.go`、WinFsp DLL 加载）需要 CI 验证，
并且发布链路必须等待 Windows 门禁通过，分两级：

1. **每 PR**（ci.yaml `test-windows` job，windows-latest）：`CGO_ENABLED=0`
   `go build -tags nocgo`（与发布产物同款标签）、`go vet ./...`、主模块
   单测（只用主模块包列表，不用 `go test ./...`——vendored cgofuse 的
   Windows 宿主测试需要真实 WinFsp）、localfs fs 冒烟
   （`scripts/ci/smoke-localfs.sh`，仅 `qrypt fs` 命令、不挂载）、以及
   `install.ps1` 的命名漂移检查与安装冒烟（`scripts/install/smoke-install.ps1`）。
   单测清单与 `scripts/ci/test-layers.sh` 的 race 层保持一致；只含
   `*_windows.go` / `*_windows_test.go` 的包必须显式列出，Windows 是它们
   唯一的编译和运行环境（如 `pkg/util`、`internal/cli/i18n`）。
   无 WinFsp 依赖，跑得快。
2. **每夜**（nightly.yaml `windows-mount` job）：安装 WinFsp（choco），
   以 localfs + 加密配置真实挂载（`scripts/ci/smoke-windows-mount.ps1`），
   经 FUSE 路径写文件，校验 `qrypt fs cat` 解密读回、后端只存加密乱码
   文件名、再经 FUSE 路径读回。这是 nocgo 宿主 + WinFsp 集成唯一覆盖
   的路径。

发布时，`release.yaml` 的 `windows-release-smoke` 会在 Windows runner 上解压
并运行实际的 amd64 发布包，通过同一份 WinFsp 挂载冒烟后才进入 release job；
Windows arm64 目前仍只做交叉编译验证。

本地（WSL）复跑第 1 级门禁用 `scripts/ci/test-windows.sh`：它从 ci.yaml 读取
包清单，交叉编译 windows/amd64 测试二进制，把工作树镜像到 Windows 系统盘后
逐包运行（有 Go 构建缓存时约 2 分钟；`--keep` 保留现场）。不能直接在 WSL
路径下启动 `.exe`：Windows 子进程继承的是 UNC 工作目录
（`\\wsl.localhost\...`），`testing.Chdir` 与 TempDir 清理在 UNC 下会失败；
WSL interop 还会把 `argv[0]` 降成文件名、把子进程 `PATH` 换成 Windows 侧
`PATH`，所以脚本经 `scripts/ci/test-windows/` 的启动器传入绝对 `argv[0]`，
`os.Args[0]` 自执行的测试（`pkg/logging`、`pkg/control` 的 crash helper）才能
通过。真实 WinFsp 挂载冒烟仍只在 nightly/release 跑。

注意：Windows 下 race 检测需要 cgo 工具链（runner 无 gcc），所以
`-race` 只在 Linux 跑。

## 离线下载冒烟（手动，需要网盘账号）

离线下载的自动化覆盖是确定性的假 provider 集成测试
（`pkg/core/offline_runner_test.go`，覆盖提交、首次观察、轮询、完成对账、取消、
重试、重启恢复、去重、fetch 暂存+传输、URL 刷新、清理与终态保护）和 Quark 请求
加密 golden 测试（`pkg/drivers/quark/offline_crypto_test.go`），两者都不需要任何
外部凭据。

真实 Quark 账号的冒烟测试**不在自动化 CI 内**，因为它需要一个已登录的 Quark
账号 cookie（并可能触发风控）。在有账号的机器上手动执行：

```bash
# 需要一个配置了 quark mount 的 qrypt.toml（cookie 有效）
qrypt mount &                                   # 离线命令需要运行中的 Core
qrypt offline add 'magnet:?xt=urn:btih:...' --parse-to /quark/downloads
qrypt offline fetch 'https://example.com/small.iso' \
  --parse-to /quark/downloads --download-to ./small.iso --wait   # 加速与非加速两条路径
qrypt offline show <task-id> --json             # 确认 staging/transfer 两个阶段
qrypt fs get /quark/downloads/small.iso ./small.iso
```

前提：账号 cookie（`mounts.params.cookie`）有效、账号未触达下载配额/策略限制；
未登录或缺少 cookie 时会返回 `offline_auth_required`。用一个直链小文件（例如一张
PNG）作为来源；把 HTML 页面 URL 当作文件来源时 Quark 会返回 provider code `25009`
（未映射的通用失败），这不是 qrypt 的问题。

该冒烟已在本机用真实账号手动执行并通过：`offline add`（云端暂存）+ `fs get`、
`offline fetch`（默认后台返回、`--wait` 阻塞并显示进度；加速会话缺失时回退到普通下载 URL、
本地传输、按网盘侧相对路径镜像目录结构、成功后清理云端副本）、
`--keep-cloud` 保留、`--download-to /加密挂载/...` 经 VFS 加密上传并 `fs get` 解密取回
（哈希一致）、`--mkdir` 新建暂存目录、`list` 默认视图、`show`、`wait --timeout`、
`cancel`（运行中任务）、`retry`（失败任务原地重排）。

### 115 / 115_open

115 的离线冒烟同样不在 CI 内，需要有效凭据：`115` 用 `mounts.params.cookie`，`115_open`
用 `mounts.params.refresh_token`；账号需要有云下载配额。分别对两个驱动执行：

```bash
qrypt mount &                                   # 离线命令需要运行中的 Core

# 单文件 + 只给 mount：走 provider 下载 URL
qrypt offline fetch 'https://example.com/small.bin' \
  --mount 115 --download-to ./small.bin --wait
qrypt offline show <task-id> --json

# 多文件磁力 + 显式暂存目录：走 VFS 读取并镜像资源文件夹
qrypt offline add 'magnet:?xt=urn:btih:...' --parse-to /115/downloads
qrypt offline fetch 'magnet:?xt=urn:btih:...' \
  --parse-to /115/downloads --download-to ./out --wait
find ./out -type f                              # 确认 <resource>/... 结构
qrypt offline show <task-id> --json             # 确认 staging -> transfer -> complete

# 保留云副本
qrypt offline fetch 'https://example.com/small.bin' \
  --mount 115 --download-to ./keep.bin --keep-cloud --wait
```

检查点：115 侧资源文件夹在本任务文件全部删除后消失；带无关条目的文件夹保留；
`offline inspect` 返回 `offline_inspect_unsupported`；`--select largest:1` 在创建任务前
被拒绝；失败任务重试时若 115 仍保留同一来源，返回 `offline_duplicate`，按文档先删除
115 任务再重试。`115_open` 用同一个流程，只把 mount 名换成 `115_open`、凭据换成
`refresh_token`。

### drime

Drime 的冒烟需要个人访问令牌（Settings → Developers → API access tokens，Files 读写权限）
和一个 `test_enabled = true` 的 mount。测试账号如果没有团队工作空间，先用
`workspace_id = 0` 跑个人空间，再用一个有 `files.view/create/update/delete` 权限的
TestWorkSpace 跑 `workspace_id = <id>`。

```bash
qrypt mount &

# 列目录、范围读、写入
qrypt fs list /drime
qrypt fs get /drime/large.bin ./large.bin
qrypt fs mkdir /drime/qrypt-smoke
qrypt fs put ./small.bin /drime/qrypt-smoke/small.bin

# 小文件（<5 MiB）与 multipart（>=5 MiB，含中断续传）分别跑一次 probe 的
# contract/crud/fs/resume/multipart 套件；测试后用 fs rm 清理 qrypt-smoke
qrypt probe test --mount drime --suite contract
qrypt probe test --mount drime --suite crud
qrypt probe test --mount drime --suite fs
qrypt probe test --mount drime --suite resume
qrypt probe test --mount drime --suite multipart
```

检查点：`root_path` 不存在时 mount 必须失败而不是回落到账号根；目录改名后子项仍可列出；
`share list` 必须返回明确的 unsupported 错误，`share create/show/update/remove` 正常；
`share receive` 能匿名打开 `https://dri.me/<hash>`、校验密码、浏览子目录并下载一个文件；
上传的 `file_hash` 和 `client_last_modified` 与本地一致；测试结束后 drime 根目录只剩
测试前已有的对象。

### koofr

Koofr 的冒烟需要应用密码（网页端 Settings → App passwords 创建）和一个
`test_enabled = true` 的 mount。Go 侧 live 冒烟经环境变量注入凭据，不落盘：

```bash
# Go live 冒烟：未设置环境变量时自动 skip；只使用 qrypt-live-* 临时目录
KOOFR_LIVE_EMAIL=... KOOFR_LIVE_PASSWORD=... \
KOOFR_LIVE_MOUNT_ID=<可选> KOOFR_LIVE_BASE_URL=<可选> \
go test ./pkg/drivers/koofr -run TestLiveKoofr -v -count=1

# probe 契约套件（koofr 无分片上传，不跑 resume/multipart）
qrypt mount &
qrypt probe test auth   --mount koofr
qrypt probe test contract --mount koofr
qrypt probe test crud   --mount koofr
qrypt probe test fs     --mount koofr
```

检查点：live 与 probe 结束后 Koofr 根目录只剩测试前已有的对象，回收站已清空
（`DELETE /api/v2.1/trash`）；链接密码只接受 6 位字母数字（`[a-zA-Z0-9]{6}`），
不符合的 passcode 在客户端即被拒绝；匿名抓取分享文件时必须带链接页作 Referer，
否则被 400 "Hotlinking not allowed" 拦截；`root_path` 不存在时 mount 必须失败；
外挂 mount（如 Google Drive）可能整体 500 `FilesNotSynced`，v1 只对主存储做完整验证。

虚拟根（`mount_id` 省略）的 live 验证步骤：

```bash
# 虚拟根：根目录应含外挂目录（如 wgdrive），进入外挂读写临时对象并跨 mount copy
KOOFR_LIVE_EMAIL=... KOOFR_LIVE_PASSWORD=... \
go test ./pkg/drivers/koofr -run TestLiveKoofrVirtualRoot -v -count=1
```

检查点：根列表 = 主存储内容 + 各在线外挂目录（离线外挂不出现）；外挂内
mkdir/upload/read 的 entry id 带 `ext:<mountId>` 前缀；主存储 ↔ 外挂的 copy 走
`toMountId` 一次成功；外挂 rename 后 mtime 被服务端重置（已知行为）；只读外挂
写操作返回权限错误。临时对象一律放在 `qrypt-vroot-<时间戳>` 目录下，结束删除
该目录并清空回收站。
凭据只放本地配置或加密环境变量，绝不提交仓库。

## 性能基线（#31）

`scripts/ci/perf-baseline.sh` 用 fake 计数驱动（`perf-localfs`）测量常驻 Core 的三类场景，
输出 Init / Resolve / ListChildren / range 次数与 P50/P95：

- 冷启动：无 Core 时启动，就绪时 `init_calls` 必须为 0（lazy mount init），
  首次 `fs list` 后恰好 1 次（只初始化被访问的 mount）；
- 热 owner：同一 Core 连续 20 次 `fs list`，10s 内存 TTL 内应为 0 次 `ListChildren`；
- TTL 与重启后命中：内存 TTL 过期但仍在一个 30s 持久化 TTL 内时应 0 次回源；
  超过持久化 TTL 后一次 list 必须回源；Core 重启后同一段读应由磁盘 read cache
  命中（0 次驱动 `Read`）。

这些数字是持久化目录缓存（#32）与 lazy mount init（#52）的合并 gate：如果
“省掉的 ListChildren 次数”、重启后 read cache 的省读量或懒加载的 Init 次数
没有实际变化，就不再继续堆缓存/启动优化。测试默认跳过，nightly 的
`Nightly gate (perf)` 任务会运行并把表格写进 job summary；本地等价命令：

```bash
./scripts/ci/perf-baseline.sh
```

基线只在测试进程内开启计数，生产路径没有额外开销。

## 本地等价命令

```bash
# 本地 CI 全量等价（静态检查 + 全部测试层）。先把 pinned 工具目录放到 PATH
# 最前：check-all.sh 自己也会安装并前置，但单独跑子门禁时不会，PATH 里其它
# 版本的 shellcheck 等会触发版本不一致。
PATH="$HOME/.cache/qrypt-tools:$PATH" ./scripts/ci/check-all.sh
./scripts/ci/test-layers.sh                # 分层测试（fast/changed/race/race-changed/race-shard/race-shard-all/vfs-stability/smoke/all/integration）
./scripts/ci/test-layers.sh race-changed   # PR 等价：只跑 diff 可达包的 -race，diff 无法落到包上时自动回退全量 race
./scripts/ci/test-layers.sh race-shard 1/4 # nightly 等价：只跑一个 race 分片（1..4）
./scripts/ci/test-layers.sh race-shard-all # 本机一次跑完 1..4 全部分片
./scripts/ci/test-layers.sh clean-temp    # 清理被杀/超时测试留下的临时目录与残留挂载（默认只清 10 分钟前的）
./scripts/ci/check-paths.sh --tree         # 本机绝对路径门禁（工作树）
./scripts/ci/check-paths.sh --refs         # 全引用路径审计（含历史）
./scripts/ci/check-hygiene.sh              # 仓库卫生：tidy -diff、actionlint、pinned shellcheck、空白/冲突标记
./scripts/ci/check-coverage.sh -print      # 覆盖率快照（不 gate）
./scripts/ci/fuzz-nightly.sh 10s           # 本地 fuzz（每 fuzzer 10s）
./scripts/ci/smoke-localfs.sh              # localfs 挂载冒烟
./scripts/ci/smoke-windows-mount.ps1       # Windows 真实挂载冒烟（需 WinFsp）
./scripts/install/check-install.sh         # 安装脚本：shellcheck + 与 updater 的发布命名漂移检查（含 install.ps1，需 pwsh）
./scripts/install/smoke-install.sh         # 安装脚本端到端冒烟（加 --docker 在容器里跑一遍）
pwsh ./scripts/install/smoke-install.ps1   # Windows 安装脚本端到端冒烟（需在 Windows 上运行）
```

脚本按用途分目录（`ci/`、`schema/`、`install/`、`release/`、`dev/`），
命名约定和每个目录的职责见 [`scripts/README.md`](../../scripts/README.md)。

### 何时可以跳过全量门禁

`check-all.sh` 是默认门禁：提交到 `main` 或合并前必须全绿。以下情况允许跳过，
但要在提交信息或 PR 里写明原因，并给出最近一次全量通过的时间：

- 只改文档、注释、示例等不影响运行时的内容。此时至少跑
  `scripts/ci/check-docs.sh`，并确认 `git diff --check` 干净。
- 只做历史重写、路径/引用脱敏、tag 重指等不改变工作树代码的操作（例如重写
  已发布历史后再强推）。
- 维护者明确允许某个版本带已知失败发布，并把修复顺延到下一个版本（例如
  v0.7.0 的已知问题留到 v0.7.1）。

`pre-push` 钩子对 `main` 和 `v*` tag 默认跑 `check-all.sh`，但会先检查这次推送
实际改动的文件：如果整个推送范围只修改 `*.md`，就自动降级为
`scripts/ci/check-docs.sh`（生成文档回归、相对链接、`git diff --check`），无需
人工声明；`QRYPT_FULL_PUSH_CHECK=1` 可强制回到全量检查。需要完全跳过钩子时可使用
`git push --no-verify` 或 `QRYPT_SKIP_HOOKS=1`，这属于上述豁免情形，跳过要在
推送说明里记录。普通分支只跑受影响包的检查，不受此限制。

`check-install.sh` 在 `ci.yaml` 的 `static` 任务中运行；`smoke-install.sh --docker`
在 `stability` 任务中运行。`scripts/install/install.sh`（Linux / macOS）与
`scripts/install/install.ps1`（Windows）是首次安装脚本：下载并校验 release，把二进制装到
用户可写目录并配置 `PATH`（Unix 用 `~/.local/bin` 符号链接 + rc 片段，Windows 用
`%USERPROFILE%\.qrypt\bin` + 用户级注册表 `PATH`）。`pkg/install` 固定两侧安装布局，
并有 Go 测试比对 `install.sh`/`install.ps1` 与 `pkg/selfupdate` 的资源命名，
不一致时 CI 失败（PowerShell 侧在 Windows 任务或任何装有 `pwsh` 的环境运行）。
`smoke-install.ps1` 在 `test-windows` 任务中运行。

## 测试并行度

除少数例外，测试都带 `t.Parallel()`。`pkg/core` 并行后 8.2s → 2.8s。测试耗时
的大头曾是少数用例里的固定等待：driver 重试的指数退避、秒级的 `PutDelay`/
`DeleteDelay`、真实外网请求和 1s 级时间界；这些已改为可注入接缝或按断言语义
按比例缩短（各测试文件内有注释说明边界余量）。`pkg/vfs` 的 311 个测试即使并行、
也多数在等 timer，仍是 fast 层的大头（序贯 `-p 1` 测得 `pkg/vfs` 约 5s、
`pkg/vfs/read` 约 6.5s、`pkg/vfs/upload` 约 3.6s；fast 层并行争用下分别约
7s/8s/8s）。fast 层在本机 8 核 darwin/arm64 上约 18s（加速前约 26s），GitHub
共享 runner 更慢，因此 `test-layers.sh` 的 `BUDGET=25` 只打印警告、不做硬失败。
race 层已覆盖 `./pkg/vfs/...` 全部子包，本机 8 核 darwin/arm64 上约 39s（47 个包，
`-p 32`；单包 Elapsed 之和 218s，`pkg/vfs/read` 一个包就占 26.5s）；vfs-stability
并行跑 3 次 `./pkg/vfs/...`，本机约 20s，超预算同样只是提示。

race 层的墙钟由最慢的几个包决定，因此拆成 `n` 个分片：`race-shard i/n` 把具体包
列表按本机实测的单包耗时切成 `n` 份，四个重包（`pkg/vfs/read`、`internal/cli`、
`pkg/crypt`、`pkg/drive`）各钉在一个分片的第一位，其余包按「最贵优先、装到当前
最轻分片」 cheapest-fit 分配，划分是确定性的（同一棵树重复跑得到同一分片）。
夜间的 `Nightly race shard (i/4)` 在各自的 runner 上并行跑，全量 `race` 仍保留为
backstop；PR 则用 `race-changed`：复用 `changed` 层的 import-closure 选择，只对
diff 可达的包加 `-race`（本机实测：改一个 driver 文件可达 11 个包、约 14s；改
`pkg/vfs/read` 这类被大量包依赖的文件则可达 28/47 个包、约 42s），diff 落不到包上
（改脚本、`go.mod`、文档、无 git checkout）时同样 fail-safe 回退全量 race，绝不
静默跳过。本地跑
`race-shard-all` 时四个分片共用一台机器，脚本会把 `RACE_P` 按分片数下调，避免
把本机 CPU 超额订阅；它只用于本机自检，不是 CI 的墙钟预期。任何 `go test -json`
层加 `QRYPT_TEST_TIMINGS=1` 会额外打印最慢的 10 个单测（并写进 CI step summary），
用来区分「包变慢」是哪个用例造成的。

### 临时目录与残留挂载

测试二进制被 kill 或撞上 `-timeout` 时不会执行 `t.Cleanup`，于是 `$TMPDIR` 下的
isolated CLI home、session 日志目录、`qrypt-receive-test-*`/`qrypt-share-test-*`/
`qrypt-offline-test-*`/`qrypt-isolated-*` 工作目录和 debug socket 会留到下一次运行；
`debug-mount.sh` 的 helper 被 SIGKILL 时还会留下一个仍然挂着的 FUSE 目录。
`test-layers.sh` 在**每个** layer 开头调用 `clean_orphan_temp` 自愈上一次运行：
只清 `qrypt-` 前缀、且 mtime 早于 `QRYPT_TEMP_MAX_AGE_MIN`（默认 10 分钟）的条目，
避免误删并发运行的目录。`$TMPDIR` 和 `/tmp` 都会扫（`debug-mount.sh` 在 socket
路径过长时会回退到 `/tmp`）。`qrypt-mount-test.*` 和 `qrypt-isolated-*` 里若有活跃
挂载，默认打印 `clean-orphan-temp: leaving still-mounted temp dir` 并**保留**——自动
清理从不卸载可能属于活跃会话的挂载，也绝不在活挂载上 `rm -rf`（那会顺着挂载删
云盘条目）；确认挂载属主已退出后，可用 `QRYPT_TEMP_FORCE_UNMOUNT=1` 先强制卸载
再清理。脚本自己创建的临时路径（`measure` 的 JSON 文件、`run_repeated`/
`race-shard-all`/diff-closure 的工作目录）登记在 registry 里，由 EXIT/INT/TERM trap
清理，Ctrl-C 不再留目录。`clean-temp` 可在不跑层的情况下手动执行；
`QRYPT_TEMP_MAX_AGE_MIN=0` 会连新条目一起清（仅在确认无其它测试进程时用）。
注意 `check-all.sh` 为稳定复用把 `GOCACHE` 固定到 `/tmp/qrypt-go-build`（可用
`GOCACHE` 覆盖），它是有意保留的构建缓存，涨大时手动删除即可。

### 本地负载与失败重试

定时器密集的测试在 CPU 被别的进程占满时会超时，这轮红灯和 diff 无关。
`test-layers.sh` 启动时先报告一次系统负载（仅在负载超过 1.5×CPU 时），
`go test -json` 层（fast/changed/race-changed/race-shard）或 `vfs-stability`
失败后，本地会**只**把失败的包串行重跑一次（失败包多于 4 个时放弃，避免把
真实回归也吞掉）：同样的包确定性失败仍是红灯，调度抖动则通过。CI 环境
（`CI`/`GITHUB_ACTIONS` 存在）和显式 `QRYPT_STRICT_FLAKES=1` 会禁用重试，
发布前自检也应按严格模式跑。重试不改变覆盖率：它只重跑失败包，不跳过任何包。

### 本机路径门禁

`scripts/ci/check-paths.sh` 拦截仓库里出现操作者本机绝对路径（home、macOS
`/Users/<name>`、`/home/<name>`、`/private/tmp/qrypt-` 子树）。`--tree` 查工作树、
`--range A..B` 查一段提交、`--refs` 做全引用审计；通用示例（`/Users/me`、
`/Users/someone`、`/Volumes/Qrypt`、`/tmp/qrypt-`）和 CI 通用 runner 家目录会被
放行。它已接进 `.githooks/pre-commit`（工作树）、`.githooks/pre-push`（推送范围）
和 `check-all.sh`。历史里的泄漏用 `scripts/dev/scrub-paths.sh` 修复：默认只演练，
`--push` 才会在重写后 force-push 所有变化的引用（先写 bundle 备份，再
`filter-branch` + `reflog expire` + `gc`，最后用 `check-paths` 复核）。完整处置
流程见 skill `qrypt-path-scrub`。

两类进程级状态让测试不能并行，且都看不出自测试自身：

- **testing 拒绝的调用与全进程视角**：`t.Setenv`/`t.Chdir` 在 `t.Parallel()`
  之后调用会 panic；`goleak.Find` 扫描进程内全部 goroutine，只要有别的测试在跑
  就永远等不到「无泄漏」，用它的测试需要独占本包。
- **被当作测试接缝的生产包级变量**：`pkg/core` 的 `DirectUploadRetryBaseDelay`、
  `pkg/vfs/upload` 写 `pkg/logging` 的 `logging.L`。
  哪个测试在跑就写哪个，两个并行就在赋值本身上竞争。
  （目标形态是实例注入：`pkg/core` 的 stream poll interval 已从包级变量改为
  per-`Core` 字段，测试按实例设定，这类接缝随之消失。）
  新增的重试/轮询接缝——`pkg/drivers/quark` 的 `retrySleep`、`pkg/drivers/p123`
  的 `partRetryWait`、`internal/cli` 的 `fileSystemIdlePollInterval`、
  `pkg/contracttest` 的 `vfsSmokeIdleInterval`——都在 `TestMain`（`m.Run`
  之前）一次性设定，所有测试看到同一值，因此不参与并行竞争。

只把写入者标为串行就够了：go 的 testing 会先把所有非并行测试跑完再恢复并行的
那些，所以串行写入者必定早于并行读取者结束。

`scripts/ci/test-parallelism.py` 维护这件事，它顺调用图传播（`pkg/core` 的
`newTaskBoundaryCore` 曾写接缝，当时调用它的测试即便自身没提过也要串行；该接缝
已实例注入化，这类传播点随之消失），也识别跨包赋值：

```bash
./scripts/ci/test-parallelism.py audit ./pkg/vfs   # 只报告，有待改动时退出 1
./scripts/ci/test-parallelism.py apply ./pkg/vfs   # 落地
```

改完**必须**跑 `scripts/ci/test-layers.sh race`。静态分析看不到「依赖另一个测试先把接缝
设成特定状态」这类顺序耦合（`pkg/mobile` 的直传测试即如此），只有 race 层兜得住。

## 版本固定策略

为保证同一提交在不同时间得到相同结果，CI 的全部质量工具和 GitHub
Action 都固定版本。

- **Go toolchain**：只以 `go.mod` 的 `go` 指令为准。workflow 用
  `go-version-file: go.mod`；`install-tools.sh` 与 `check-all.sh` 都从
  `go.mod` 解析版本（本地只要求同一 minor 且 patch 不低于它，可用
  `QRYPT_GO_TOOLCHAIN` 临时覆盖）。
- **Go 工具**：版本集中在 `tools.go`（staticcheck、golangci-lint、
  govulncheck、shellcheck、actionlint），由 `install-tools.sh` 安装到缓存目录，
  `check-hygiene.sh` 会断言 shellcheck 的实际版本与 `tools.go` 一致。
- **GitHub Actions**：按 commit SHA 固定（Dependabot 负责提出升级 PR）。

工具版本升级是刻意行为：更新版本号/SHA 并提交，让 CI 结果可追溯。
