# 命令行参考

## 通用约定

- 配置文件参数只出现在需要配置的具体命令上，不是根命令全局参数。
- 省略 `--config` 时，依次查找：
  1. `./qrypt.toml`
  2. `~/.qrypt/qrypt.toml`
  3. Unix：`$XDG_CONFIG_HOME/qrypt/qrypt.toml`，默认 `~/.config/qrypt/qrypt.toml`
  4. Windows：`%AppData%\qrypt\qrypt.toml`
- 界面语言按 `--lang` → `QRYPT_LANG` → 系统 locale → 英文的顺序选择，支持 `en` 和 `zh-CN`。帮助、内置命令以及 `fs`/`offline` 的人类可读输出会随语言切换；`--json` 输出、诊断报告、表格头、状态/类型等稳定代码、错误信息和日志保持英文。需要稳定英文输出时设置 `QRYPT_LANG=en` 或传入 `--lang en`；脚本解析结构化结果时应使用 `--json`。
- `REMOTE` 表示 qrypt 虚拟文件系统路径；`LOCAL` 表示本机路径。
- `fs get` 的 `LOCAL` 为 `-` 时写入标准输出。
- `fs put` 的 `LOCAL` 为 `-` 时读取标准输入。
- 支持 `--json` 的查询命令会向标准输出写入稳定的 JSON，状态提示和错误写入标准错误。
- 命令不再在每次执行时打印所用配置文件路径；需要确认时用 `qrypt config path`。
- 路径参数中的 `~` 会被展开为用户主目录。

### 帮助与发现

帮助是分层的，每一层都给出下一步可执行的命令：

- **出错时**：用法错误（拼错的 flag、缺少参数、拼错的子命令）会以一条可复制的下一步命令结尾（`Next:` 段）；子命令名接近时会给出 `Did you mean this?` 建议。
- **组概览**：不带子命令运行一个命令组（如 `qrypt fs`、`qrypt offline`）会打印该组的帮助与示例，而不是报错。
- **命令帮助**：每个命令都有摘要、使用场景说明和可复制示例；`--advanced` 展开进阶 flag：

  ```sh
  qrypt offline fetch --help --advanced
  ```

  进阶 flag 默认不出现在帮助里，但仍可正常使用。
- **机器可读**：`qrypt schema [COMMAND]` 以 JSON 输出子命令、参数与 flag，供脚本、编辑器、GUI 使用，无需解析渲染后的帮助文本：

  ```sh
  qrypt schema offline fetch
  ```
- **补全**：内置 shell 补全脚本。

  ```sh
  qrypt completion bash   # 也支持 zsh、fish
  ```

### 退出码

脚本可依赖以下进程退出码，语义保持稳定：

| 码 | 含义 |
|---|---|
| 0 | 成功 |
| 1 | 运行时/传输错误（网络、驱动等） |
| 2 | 用法错误（参数或 flag 拼错） |
| 3 | 操作部分成功（如目录复制有文件成功也有失败） |
| 4 | `fs check` 发现两端树存在差异 |
| 130 | 被 SIGINT 中断 |

## 配置

创建配置文件：

```sh
qrypt config init [PATH]
```

默认写入 `./qrypt.toml`。已有文件不会被覆盖；确认覆盖时使用 `--force`。

验证配置但不连接远端：

```sh
qrypt config validate [--config PATH]
```

验证包括未知配置键、配置版本、mount 名称、驱动类型、驱动必填参数、加密、缓存和带宽设置。

查看已屏蔽密码等敏感字段的配置：

```sh
qrypt config show [--config PATH]
```

查询当前解析到的配置文件路径（`--config` 优先，否则按搜索顺序取第一个存在的文件；找不到时报错）：

```sh
qrypt config path [--config PATH] [--json]
```

导出 rclone 兼容密码：

```sh
qrypt config export-rclone-password MOUNT_NAME [--config PATH]
qrypt config export-rclone-password --password-file PATH [--salt SALT]
printf '%s' "$PASSWORD" | qrypt config export-rclone-password --password-stdin
```

直接输入密码时优先使用 `--password-file` 或 `--password-stdin`。`--password` 会暴露在 shell 历史和进程参数中。

### 共享凭据

同一账号挂载多个目录时，凭据只维护一份：

```sh
qrypt credential login --type quark
qrypt credential add main --type quark --param cookie="..."
qrypt credential list
qrypt credential show main
qrypt credential set main --param cookie="..."
qrypt credential remove main
```

`credential login` 通过扫码获取 cookie 并保存为共享凭据，详见[夸克网盘扫码登录](quark-login.md)。也可以在已有 cookie 时直接 `credential add`。

凭据保存账号级参数（cookie、refresh token、用户名密码等），轮换与刷新由 qrypt 统一维护。`credential remove` 要求先移除引用它的挂载；加 `--purge` 会同时删除已持久化的会话目录。`qrypt credential test NAME [--param k=v]` 可以只认证一次而不挂载，用于确认凭据和网络是否可用。

已有内联凭据的旧挂载可以一次性转换：

```sh
qrypt credential adopt docs --name main
qrypt credential adopt docs --name main --delete-legacy
```

它会把挂载里的凭据级参数移到新凭据、让挂载引用该凭据，并在账号匹配时采纳旧的轮换状态；`--delete-legacy` 才会删除旧的挂载状态文件。

参数值支持 `key=@文件路径` 和 `key=-`（从标准输入读取），避免密钥进入 shell 历史：

```sh
qrypt credential add main --type quark --param cookie=@cookie.txt
printf '%s' "$COOKIE" | qrypt credential add main --type quark --param cookie=-
```

### 管理挂载

```sh
qrypt mount add docs --credential main --param root_path=/Docs
qrypt mount add photos --credential main --param root_path=/Photos --password "..."
qrypt mount add vault --credential main --param root_path=/Vault --password "..." \
  --salt "..." --filename-encryption obfuscate --filename-encoding base64 --content-dedup
qrypt mount list
qrypt mount set docs --param root_path=/Documents
qrypt mount set docs --credential other-main
qrypt mount set docs --password "new-secret" --force
qrypt mount remove docs [--purge]
```

`mount add` 的驱动类型来自所选凭据，只需配置 `root_path` 等挂载级属性。加密参数与 `[mounts.encryption]` 一一对应：`--password` 启用加密，`--salt`、`--filename-encryption`（`standard`/`obfuscate`/`off`）、`--filename-encoding`（`base32`/`base64`）、`--content-dedup` 调整细节；除密码外的加密参数都必须与密码一起使用，密码可以通过 `--password`、`--password-file` 或 `--password-stdin` 提供。`mount set` 同样支持这些加密参数，但一旦启用加密就不能再退回明文模式；修改已有加密的密码、盐或文件名模式必须加 `--force`，因为远端已有数据可能无法再读取。`mount remove --purge` 会同时删除该挂载的本地状态目录；挂载名 `add`、`set`、`remove`、`list` 保留给子命令，名称冲突时用 `qrypt mount --name NAME` 单独挂载。

配置文件的修改不会热更新到正在运行的挂载进程；执行 `qrypt config validate` 确认配置后，重启 `qrypt mount` 才会生效。

## 挂载

```sh
qrypt mount [MOUNT_NAME] [--config PATH] [--mount-point PATH] [--stop-core]
qrypt unmount [MOUNT_POINT | MOUNT_NAME]
```

`qrypt mount` 通过常驻 Core 挂载：Core 尚未运行时先按需启动（懒启动），再把 FUSE 卷交给 Core 托管。省略 `MOUNT_NAME` 时挂载配置中的全部云盘；指定 `MOUNT_NAME` 时通过子树视图只挂载该云盘，根目录就是该云盘内容。省略 `--mount-point` 时读取配置中的 `[mount].mount_point`。运行时 socket 使用配置目录下的内置路径，无需手工指定。

卷挂载完成后命令即返回：`Ctrl+C`、`SIGTERM` 只卸载卷（detach），Core 及其缓存继续运行，后续命令可以复用；需要连 Core 一起退出时加 `--stop-core`。也可以另开终端执行 `qrypt unmount`：不带参数时卸载唯一的挂载，也可以按挂载点或名称指定。如果 Core 进程被强行结束，qrypt 会在下次挂载时自动识别并清理残留挂载点；仍失败时参见[挂载点残留](troubleshooting.md#挂载点残留)。

测量吞吐时可以用隔离挂载。隔离挂载不使用常驻 Core，仍走独立的进程内挂载路径，把挂载点、运行目录和缓存都放在临时目录，强制只读，并自动为该作用域开启探针测试：

```sh
qrypt mount --isolated --name quark-encrypt --isolated-log-level debug
```

挂载成功后会向标准输出打印一段 JSON（`mount_point`、`qrypt_home`、`config`、`mounts`），供脚本定位临时挂载点；正常退出（`Ctrl+C`、`SIGTERM`、`SIGHUP`）或出错返回时自动卸载并删除临时目录。进程被 `SIGKILL` 或机器断电时来不及清理，会留下临时目录和失联的挂载点，可用 `./scripts/ci/test-layers.sh clean-temp` 回收（残留挂载需要 `QRYPT_TEMP_FORCE_UNMOUNT=1` 才强制卸载）。`--isolated-cache` 调整读缓存大小（默认 `2G`），`--isolated-log-file` 把结构化日志写到指定文件，`--isolated-keep` 保留临时目录以便排查。也可以在隔离挂载上运行 `qrypt probe tune read`、`qrypt probe test read --path` 等只读探针，不需要修改配置文件里的 `test_enabled`。

## 常驻 Core

```sh
qrypt core serve [--detach | --foreground] [--keep] [--idle-timeout 20m] [--log FILE]
qrypt core status [--json]
qrypt core ops list [--state STATE] [--limit N] [--json]
qrypt core ops show ID [--json]
qrypt core ops reconcile [--apply] [--forget ID ...] [--reason NOTE] [--json]
qrypt core stop [--drain] [--force]
```

缓存、上传日志和挂载状态由 Core 持有。同一份工作目录（`storage.work_dir`，未配置时是 `~/.qrypt`）同一时刻只允许一个 Core，避免两个进程同时写上传日志和读缓存索引。`qrypt core serve` 启动后会常驻，`core status` 查看状态，`core stop` 请求退出。

- `--detach` 在后台启动（重新执行自身并脱离当前会话），命令立即返回；配合 `--log FILE` 记录后台日志。`--foreground` 在当前终端运行。
- 默认 20 分钟没有活动（无挂载、无进行中的任务或上传）后自动退出；`--keep` 关闭空闲退出，`--idle-timeout` 调整空闲时间。
- 由 `qrypt mount` 或 `qrypt fs` 等命令按需启动的 Core 不会加 `--keep`，因此同样会在空闲后自动退出；有 FUSE 挂载或未完成的上传/任务时不算空闲。
- `core status --json` 同时给出 control 端点（`endpoint`，Unix socket 或 Windows named pipe）、`network` 与 `run_dir`，以及 `running`、`pid`、`protocol_version`、`version`；这些值只由配置文件与运行时目录推导，Core 未启动时同样会输出。其他程序按 `endpoint` 直连 Core。`core endpoint` 已弃用，仅作为下个 minor 移除前的隐藏别名保留。
- 启动时会记录配置指纹。用不同配置再次启动会被拒绝，需要先停止再用当前配置重启；`core status` 在 Core 未运行时显示 `stopped`，锁仍被持有但控制端点不可达时显示 `unreachable` 并给出持锁进程。
- 客户端连接 Core 时会校验 control 协议版本、qrypt 版本与配置指纹。升级二进制或修改配置后，旧的 Core 不会继续服务新客户端：先 `qrypt core stop`（或重启 Core）再重试。
- 在 Core 运行期间，其他会打开同一工作目录的进程（再次 `core serve`、隔离挂载等）会被拒绝并提示已有运行时持有该状态；先 `qrypt core stop`。`qrypt mount` 与 `qrypt unmount` 经 Core 的控制端点工作，可以与 `qrypt core serve` 同时使用。
- 写操作在 `<work_dir>/operations/` 下保留文件型记录（每条 `ID.json`，原子写入）。`core ops list/show` 只读查看这些记录：`--state pending` 只列仍需恢复或对账的项，`core status` 的 `operations_pending` 与 `pending_operation_ids` 给出计数与有界 ID 列表。中断后重试同一 operation ID 会回放已记录结果；无法判断是否生效的写入返回 `outcome_unknown` 并保持待对账，不会盲目重写。`core ops reconcile` 对账待处理记录：默认只读报告每项会落到 `applied`、`absent` 还是 `unobservable`；`--apply` 只收口能验证后置条件的记录（已生效记为成功、可证明未生效记为 `absent`），不重放任何远端写；仍无法观察的项保持 `reconciliation_required`。`--apply --forget ID` 显式放弃一条待对账记录（可加 `--reason` 审计说明），记录进入 `abandoned` 终态并保留可见，不会被自动清理或再次重放。旧版本 qrypt 不识别该目录、会直接忽略其中的文件，因此升级或临时降级不会破坏已完成的数据。
- 目录列表缓存（`[list_cache]`）默认把每个目录的远端列表持久化到 `<work_dir>/cache/lists/`，30 秒内重复 `fs list` 不再访问网盘；用 `fs list --refresh` 立即回源，`storage.list_cache_dir` 可改目录位置，`list_cache.max_size` 限制每个 mount 的占用。
- 所有 `qrypt fs` 命令都经常驻 Core 的数据面执行：Core 未运行时先按需启动，因此它们与 `qrypt mount` 可以同时使用。`fs cat` 以流式响应读取，大文件不会在 CLI 或 Core 进程中整体缓冲；`fs put` 经 Core 的可续传上传会话写入（分块写入 + 提交），不再使用旧的 create/write/flush 三连；控制面协议为 v2，连接旧版 Core 时会提示先 `qrypt core stop` 再重试。`fs put`/`fs rm` 的 `--wait-timeout` 等的是目标路径自己的上传/删除任务，不会因为同一 Core 里其他路径仍在传输而超时。`fs copy` 由 Core 调用驱动的直接复制接口完成，完成后会立即失效源/目标目录的列表缓存并通知 FUSE 会话，重复执行 `fs list` 立即可见；`fs copy --dry-run` 与 `fs list --remote-names` 同样经数据面完成。`fs sync` 在两端都是虚拟路径时由 Core 作为可查询的长操作执行（进度可查、可取消），等待上传完成时调用 Core 的整机落定接口（`/v1/fs/idle`）；一端是本机路径时退化为 CLI 进程内执行。CLI 不再保留进程内文件系统路径，也没有环境变量可以绕过 Core。
## HTTP 网关

```sh
qrypt http serve [--listen 127.0.0.1:8800] [--token TOKEN] [--allow-origin ORIGIN] [--tls-cert FILE --tls-key FILE]
```

`qrypt http serve` 为常驻 Core 提供 HTTP API，供浏览器或脚本访问同一份挂载视图。网关是独立进程，通过本地 control 端点访问 Core，Core 本身不监听网络端口；Core 未运行时先按需启动。v1 提供只读端点，v2 增加写入端点。

- 默认只监听 `127.0.0.1:8800`。监听非回环地址时必须同时提供 `--tls-cert` 与 `--tls-key`，否则拒绝启动。
- 除 `/v1/health` 外所有请求都需要 `Authorization: Bearer <token>`。省略 `--token` 时读取环境变量 `QRYPT_HTTP_TOKEN`，仍为空则生成随机 token 并打印一次。
- 浏览器跨域访问需要把页面来源加进 `--allow-origin`；未指定时只接受本机来源。反向代理场景用 `--allow-host` 追加允许的 `Host` 头。
- 只读端点：`GET /v1/health`、`GET /v1/session`、`GET /v1/mounts`、`GET /v1/tasks`、`GET /v1/events`（SSE）、`GET|HEAD /v1/fs/read`、`GET|HEAD /v1/fs/download`、`GET|POST /v1/fs/list`、`GET|POST /v1/fs/stat`。
- 写入端点（v2）：`POST /v1/fs/upload?path=PATH[&offset=N][&wait=1]` 接收原始字节流并按 offset 续传，默认单请求上限 64 MiB，结束后 Flush 并返回 `path/offset/pending/task`；`GET /v1/fs/upload/status?path=PATH` 返回已写入大小与是否仍有 pending 上传；`POST /v1/fs/mkdir`、`/v1/fs/remove`、`/v1/fs/rename`、`/v1/fs/copy`、`/v1/fs/truncate` 使用 JSON 请求体。`create/write/flush` 等低层端点仍返回 405，写入统一走 upload。
- 幂等与 CSRF：写请求可带 `X-Qrypt-Operation-Id`，相同 id 的重试会重放首次结果而不重复执行；结果不确定时返回 `outcome_unknown`，同 id 重试返回 `operation_in_progress` 或 `outcome_unknown` 而不是成功。携带 Cookie 的写请求必须同时发送 `X-Qrypt-CSRF-Token`（值为 bearer token），否则返回 403；纯脚本客户端只用 Authorization 即可。
- 大文件读取支持 `Range`、`If-Range`、`If-None-Match`/`ETag` 与 `HEAD`，下载走 `/v1/fs/download` 并返回附件名。

```sh
export QRYPT_HTTP_TOKEN=$(openssl rand -hex 20)
qrypt http serve --detach
curl -H "Authorization: Bearer $QRYPT_HTTP_TOKEN" "http://127.0.0.1:8800/v1/fs/list?path=/cloud"
curl -H "Authorization: Bearer $QRYPT_HTTP_TOKEN" -H "Range: bytes=0-1023" \
  "http://127.0.0.1:8800/v1/fs/read?path=/cloud/movie.mp4" -o head.bin

# v2: 写入、断点续传与幂等重试
curl -X POST -H "Authorization: Bearer $QRYPT_HTTP_TOKEN" \
  --data-binary @local.bin "http://127.0.0.1:8800/v1/fs/upload?path=/cloud/local.bin&wait=1"
curl -X POST -H "Authorization: Bearer $QRYPT_HTTP_TOKEN" \
  -H "X-Qrypt-Operation-Id: mkdir-cloud-backup" -H "Content-Type: application/json" \
  -d '{"path":"/cloud/backup"}' "http://127.0.0.1:8800/v1/fs/mkdir"
```

## 文件系统操作

```sh
qrypt fs list [REMOTE] [--json | --jsonl] [--human] [--refresh]
qrypt fs find [REMOTE] NAME [--json]
qrypt fs df [MOUNT] [--json] [--bytes]
qrypt fs du [REMOTE] [--json] [--bytes]
qrypt fs stat REMOTE [--json]
qrypt fs cat REMOTE
qrypt fs get REMOTE LOCAL [--force]
qrypt fs put LOCAL REMOTE [--wait-timeout DURATION]
qrypt fs copy SOURCE DESTINATION [--recursive] [--force] [--dry-run] [--detach] [--json]
qrypt fs mkdir REMOTE
qrypt fs mv SOURCE DESTINATION [--json]
qrypt fs rm REMOTE [--recursive] [--detach] [--wait-timeout DURATION] [--json]
qrypt fs pending [--verbose | --json]
qrypt fs journal [--config PATH | --cache-dir PATH] [--json]
```

`fs` 命令组支持 `--config PATH`，既可写在子命令前，也可写在子命令后：

```sh
qrypt fs --config PATH list /
qrypt fs list / --config PATH
```

`get` 和单文件 `copy` 默认拒绝覆盖文件；明确覆盖时使用 `--force`。`copy` 直接通过驱动在远端路径之间复制文件。复制目录时使用 `--recursive`，目标路径会作为父目录并追加源目录名，例如 `/src/parent -> /dst` 会写入 `/dst/parent/...`；目录会自动创建，已有文件默认跳过，`--force` 会覆盖已有文件。目录复制遇到读取、创建目录或复制文件错误时会停止并返回失败；`--json` 会输出逐项 `entries`，标记 `ready`、`copied`、`skipped` 或 `failed`。`copy` 支持 `--dry-run`：只枚举并输出将传输的文件计划（`--json` 时输出结构化计划），不执行任何复制。目录复制部分成功（有文件复制成功也有失败）时退出码为 3，全部失败时为 1。`put` 和 `rm` 会等待异步远端操作完成，可通过 `--wait-timeout` 调整最长等待时间。目录级 `copy --recursive --detach` 与 `rm` 删除目录时的 `--detach` 会立即返回，由 Core 在后台执行并打印一个 operation ID；不带 `--detach` 时仍等待并保持原有输出与退出码。detached 操作可用控制面查询进度、结果或取消（见 `docs/for-developer/control-protocol.md` 的 long operation handles），取消不会回滚已经生效的效果。

`list` 支持 `--jsonl`（JSON Lines）：每行输出一个条目的 JSON，适合大目录流式消费（`jq -s` 可聚合）；`--json` 与 `--jsonl` 互斥。`list --human` 以 K/M/G/T 显示大小。

目录列表会持久化复用：默认在 30 秒内（`[list_cache] ttl`，可按 mount 覆盖；设为 `0` 关闭）的重复 `list` 直接使用上次从网盘取回的列表，不再访问网盘。因此通过其他设备或网页端修改的目录，最多延迟一个 TTL 才能看到；需要立即回源时使用 `list --refresh`。列表缓存只保存远端原始列表，本地的 pending 上传、改名影子与延迟删除仍会动态叠加。`find` 递归查找名字包含 `NAME`（大小写不敏感）的条目，`--json` 输出匹配条目列表。

`check A B` 比较两个目录树（`A`/`B` 可为 `/MOUNT/...` 虚拟路径或本机路径，至少一端是虚拟路径）：逐文件比对大小与修改时间（`--hash` 或 `--compare=hash` 时再比内容哈希），输出缺失/多余/不一致清单，`--json` 输出结构化结果。退出码 0 一致、4 有差异。文件与目录类型不一致会报告 `type` 差异。加密挂载透明处理：本地明文目录可直接与加密挂载比对；`--hash` 需要网盘提供内容哈希（已支持：阿里云盘 sha1、115 sha1、百度网盘 md5、OneDrive sha1；加密挂载下本地会使用远端 nonce 重算密文哈希，全程不下载文件正文）。`--compare=mtime-only` 只按修改时间判定差异（忽略大小差异，内容变了但大小与 mtime 都没变会被当作一致）。`du` 统计目录树文件数与总字节数；`df` 显示所配置驱动的空间（默认逐 mount 列出；`MOUNT` 参数或 `--mount` 只看单个）。两者默认人类可读大小，`--bytes` 输出原始字节，`--json` 输出数字。`rm`/`mv` 支持 `--json` 输出结构化结果。

`sync SOURCE DESTINATION` 单向同步：让 `DESTINATION` 匹配 `SOURCE`（`SOURCE` 权威，至少一端是虚拟路径）。默认只新增缺失文件、更新变化文件（大小，`--hash` 时含内容哈希），**不删除** `DESTINATION` 多余文件；`--delete` 才删除。`--compare` 选择比较策略：`size-mtime`（默认）、`mtime-only`（只看修改时间，忽略大小差异）、`hash`（等价 `--hash`）。`sync` 默认对支持后端内容哈希的网盘（阿里云盘 sha1、115 sha1、百度网盘 md5、OneDrive sha1）自动启用哈希比对，能检测同大小内容变化；无后端哈希的网盘（如夸克）自动降级为大小比对。注意：`mtime-only` 在无法保留 mtime 的网盘（如夸克，只记录上传时间）上会每次全量重传——只有明确知道目标端 mtime 可靠时才使用。上传会把源文件 mtime 传播给目标端；若目标网盘无法保留 mtime（如夸克，只记录上传时间），则 mtime 差异不触发内容重传（按 size/hash 判定），避免每次同步全量重传。文件/目录类型冲突默认不覆盖（报告 `conflict`，退出码 3），可用 `--conflict=skip` 跳过或 `--conflict=source` 让源端胜出。`--dry-run` 只输出计划不产生任何写入（退出码 0）；`--json` 输出结构化计划/结果（含 add/update/delete/skip/conflict/failed 汇总与按路径排序的条目）。同步执行顺序保证先建目录再传文件、先删子项再删目录；单个文件失败不中断其余文件，存在失败时退出码 3。同步会等待所有上传完成后才返回（不设超时，慢网盘不会误报失败）；Ctrl-C 可中断，中断后会话保留，用 `--resume` 继续。`sync` 在两端都是虚拟路径（`/MOUNT/...`）时由 Core 执行，因此可以被查询和取消；其中一端是本机路径时仍在 CLI 进程内执行。`--detach` 立即返回 operation ID，`--json`/摘要与退出码语义与等待模式一致。`--resume` 继续上次中断/部分失败的会话：只重试未完成和失败的文件，不重新扫描两棵树。会话计划保存在工作目录的 `sync/` 子目录（默认 `~/.qrypt/sync/`，同一对源/目标共享一个会话目录），全部完成后自动清除，中断遗留的会话 7 天未动会在下次同步时自动清理；`--dry-run` 不写任何会话。

`fs journal` 是只读报告。会改写上传日志的 `fs journal replay/prune` 已移除：日志由常驻 Core 持有；写入记录的对账与显式放弃由 `qrypt core ops reconcile` 完成（默认 dry-run，`--apply` 收口，`--forget` 放弃）。

## 文件名加解密

```sh
qrypt crypt encode [MOUNT] NAME [--json]
qrypt crypt decode [MOUNT] NAME [--json]
```

`encode` / `decode` 用指定 mount 的 `[mounts.encryption]` 配置对文件名逐段加解密，用于对照网盘后端存储的密文文件名和本地明文路径：

```sh
qrypt crypt encode [MOUNT] "hello.txt"    # 明文 → 密文（验证网盘里应显示的名字）
qrypt crypt decode [MOUNT] "b4l6g..."     # 密文 → 明文（反查本地对应文件）
```

`MOUNT` 省略时使用第一个配置了加密的 mount。加密方向与挂载时 VFS 对后端文件名使用的算法一致（同一 password/salt/编码，可逐段处理多级路径）。未加密的 mount 会报错。原 `fs crypt-encode` / `fs crypt-decode` 保留下个 minor 的隐藏别名，运行时会提示迁移。

## 离线下载

`offline` 命令组通过本机控制 socket 把远程资源交给网盘侧的离线下载服务，并在同一个任务模型里观察、控制和拉取结果。需要运行中的 `qrypt mount`，当前支持该能力的驱动为 `quark`、`115` 和 `115_open`。

```sh
qrypt offline add SOURCE [--parse-to /MOUNT/DIR | --mount NAME] [--mkdir]
                       [--select all|largest[:N]] [--include GLOB] [--exclude GLOB]
                       [--name TITLE] [--new] [--idempotency-key KEY] [--wait] [--json]
qrypt offline fetch SOURCE [--parse-to /MOUNT/DIR | --mount NAME] --download-to PATH
                         [--wait] [--flat] [--keep-cloud] [--mkdir]
                         [--workers N] [--chunk-size SIZE]
                         [--select ...] [--include GLOB] [--exclude GLOB]
                         [--name TITLE] [--new] [--idempotency-key KEY] [--json]
qrypt offline inspect SOURCE [--parse-to /MOUNT/DIR | --mount NAME] [--select ...] [--json]
qrypt offline list [--all] [--state STATE] [--mount NAME] [--limit N] [--json]
qrypt offline show TASK_ID [--json]
qrypt offline cancel TASK_ID
qrypt offline retry TASK_ID
qrypt offline rm TASK_ID | --finished [--mount NAME]
qrypt offline wait TASK_ID [--timeout DURATION] [--json]
```

常用流程：

```sh
qrypt offline add magnet:?xt=urn:btih:... --parse-to /quark/downloads
qrypt offline wait <task-id>
qrypt fs get /quark/downloads/<file> ./<file>
```

`cancel` 只对仍在执行的任务有效；已结束的任务用 `qrypt offline rm` 从任务列表移除（不删除云盘或本地文件），`--finished` 一次移除全部已结束任务。

来源格式、目的地规则、两阶段 fetch、并发参数和错误码见[离线下载](offline-download.md)。

## 分享与接收

`share` 命令组管理自己创建的分享链接（同步调用，不产生任务）；`receive` 命令组浏览、转存和下载别人的分享（转存与下载是持久化任务）。两者都通过本机控制 socket 与运行中的 Core 通信；provider 由挂载或链接识别，不需要 provider 名。当前支持该能力的驱动为 `quark`。

```sh
qrypt share create PATH... [--mount NAME] [--name TITLE]
                          [--expires 1d|7d|30d|forever] [--passcode[=CODE]]
                          [--limit-visits N] [--json]
qrypt share list | show | update | remove ...
qrypt receive inspect LINK [--passcode[=CODE]] [--mount NAME] [--dir ID] [--json]
qrypt receive save  LINK (--to /MOUNT/DIR | --mount NAME)
                          [--select ...] [--include GLOB] [--exclude GLOB]
                          [--mkdir] [--new] [--idempotency-key KEY] [--no-wait]
qrypt receive fetch LINK [--to /MOUNT/DIR] --download-to PATH
                          [--keep-cloud] [--workers N] [--chunk-size SIZE]
                          [--select ...] [--new] [--no-wait]
qrypt receive list | show | cancel | retry | wait ...
```

`share` 的链接操作是同步的；`receive save/fetch` 默认阻塞到终态，`--no-wait` 在任务受理后返回。`--passcode=CODE` 指定提取码，只写 `--passcode` 时 `share` 生成新提取码、`receive` 从 stdin 读一行。提取码默认掩码，`--show-secrets` 才显示明文。部分条目失败时退出码为 `3`。

常用流程：

```sh
qrypt share create /quark-download/report.pdf --expires 7d --passcode
qrypt receive save https://pan.quark.cn/s/xxxx --to /quark-download/inbox --mkdir
qrypt receive fetch https://pan.quark.cn/s/xxxx --to /quark-download/inbox --download-to ~/Downloads
```

链接与落点规则、提取码、同 provider 限制和错误码见[分享与接收](share.md)。

## 驱动信息

```sh
qrypt driver list [--json]
qrypt driver schema NAME [--json]
```

`schema` 展示驱动参数类型、必填项、默认值、示例和敏感字段标记。

## 调试

调试相关命令分成两组，边界固定、不互相隐藏：`debug` 只读，`probe` 可能写入本地缓存、远端测试数据或注入故障（使用可变控制端点）。两组命令的路径不迁移、不合并；选择命令组时应按是否允许写入判断。调试命令通过运行目录中的内置 debug socket 连接运行中的 server。Unix-like 系统使用 socket 文件，Windows 使用 named pipe。

```sh
qrypt debug collect [REMOTE] [--dest DESTINATION] --mount NAME
qrypt debug watch [REMOTE] [--jsonl] --mount NAME
qrypt debug raw ENDPOINT
qrypt debug bundle [REMOTE] [--dest DESTINATION] --mount NAME --out FILE [--force]

qrypt probe test TEST [probe flags]
qrypt probe bench TEST [benchmark flags]
qrypt probe cache clear --mount NAME
qrypt probe cache invalidate --path REMOTE
qrypt probe fault read --path REMOTE --kind KIND [flags]
qrypt probe fault list
qrypt probe fault clear [--id ID]
qrypt probe tune read --mount NAME --mount-point DIR --path REMOTE [--size SIZE] [--rounds N]
qrypt probe ab read --mount NAME --mount-point DIR --path REMOTE [--a SHAPE] [--b SHAPE] [--rounds N] [--json]
```

`collect`、`watch` 和 `bundle` 需要用 `--mount NAME` 指定挂载；`--mount` 可重复传入，确需检查全部挂载时使用 `--all-mounts`。`debug watch --jsonl` 适合管道式消费。

`probe test` / `probe bench` 只使用配置中设置了 `test_enabled = true` 的挂载。`probe cache clear` 清空指定挂载的持久化和内存读缓存，`probe cache invalidate --path` 只清理单个文件；两者都保持挂载运行，适合脚本测量缓存未命中的加载速度。`probe fault read` 在运行中的挂载上注入一次读故障（`stall`、`truncate`、`status`、`delay` 或 `rate`），用于验证超时、重放和状态重试，规则用 `probe fault list/clear` 查看和清除。`probe tune read` 对一个已存在的文件扫描交互窗口、预读深度和批量下载形状，输出最快形状和可直接粘贴的 `qrypt.toml` 配置；它只读文件，不需要写权限。`probe ab read` 对同一文件做交替顺序的 A/B 读测（默认 A 是驱动默认策略），输出每轮吞吐/TTFB、中位数比值和胜者，两侧各自的 `resolved_plan` 一并打印；形状用 `window=4m,prefetch-window=4m` 这样的键值串描述，适合验证某个读策略覆盖是否真的比默认更快。测试项、输出含义和完整调试流程见[调试文档](../for-developer/debug.md)。

任务控制：

```sh
qrypt control task cancel TASK_ID
qrypt control task retry TASK_ID
```

上传队列异常时使用 `fs journal`，说明见[上传队列](troubleshooting.md#上传队列)。

## 版本与补全

```sh
qrypt version [--json]
qrypt --version
qrypt completion bash
qrypt completion zsh
qrypt completion fish
qrypt completion powershell
```

## 升级

```sh
qrypt upgrade
qrypt upgrade --check
qrypt upgrade --to <版本>   # 进阶：安装指定版本（可降级）
qrypt upgrade --force       # 进阶：当前不是发行版时仍继续
```

`qrypt upgrade` 拉取当前平台最新的正式 release，校验 `qrypt_<版本>_checksums.txt` 中的 sha256，校验通过后原子替换正在运行的可执行文件。文件先下载到临时目录，校验成功前不会改动现有二进制，因此下载失败或校验不匹配都会保留当前版本。

- `--check` 只报告当前版本与最新版本，不下载也不写入。
- `--to <版本>` 安装指定 release（例如 `v0.5.5`），可与当前版本相同或更旧。
- `--force` 在无法比较的构建（如 `v0.5.5-10-g9d16c54` 这类 `git describe` 版本）下仍继续；默认会拒绝。
- `--json` 输出单个 JSON 结果（含当前版本、目标版本与结果状态），进度信息写入标准错误。

替换的是当前运行的可执行文件本身，指向它的符号链接保持有效。可执行文件不可写时，命令不会自行提权，而是打印需要以相应权限重跑的命令（Unix 上形如 `sudo <路径> upgrade`）。

### 卸载

```sh
qrypt uninstall
qrypt uninstall --yes
qrypt uninstall --purge --yes   # 进阶：连同 ~/.qrypt 下的数据一起删除
```

`qrypt uninstall` 卸载安装脚本创建的 qrypt，并移除安装脚本写入的 `PATH` 配置。默认**保留**你的 qrypt 数据（配置、缓存、日志、会话）；加 `--purge` 才会一并删除。默认会先确认，`--yes` 跳过确认；没有可删除内容时命令成功返回并提示 `nothing to remove`。

