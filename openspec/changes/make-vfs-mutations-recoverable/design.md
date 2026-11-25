# Design

## Context

写操作已统一经单 owner Core 的数据面执行（`pkg/core/ownerlock` 保证同一 state 目录单写者），但 durability 只靠 `pkg/control/operation.go` 的进程内 `operationMemo`：TTL 10 分钟、最多 1024 条、仅对成功响应做内存回放，进程重启即丢。结果是：

- 崩溃后同 ID 重试会再次执行远端写（重复 mkdir/remove/rename/覆盖）；
- 超时/断连时 handler 无法区分“可能已生效”和“确定失败”，可能把未知结果当成功或可重试失败；
- 没有跨进程可查询的操作视图，用户/运维只能看日志猜测。

本轮只解决上述 durability 与可见性，不触碰上传 journal、对象模型与磁盘格式。

## Goals

- 写入口跨 Core 重启幂等：同 operation ID + 同请求指纹重试只回放记录。
- 未知结果绝不伪装成成功、绝不自动重试破坏性步骤。
- 重启后能按可验证的远端后置条件分类，并让 unknown 显式可见、可查询。
- 无新增依赖、无 BREAKING 磁盘格式、旧版本可继续运行。

## Non-goals（明确不做）

- 事务账本、对象身份/父关系/位置修订/上传代/内容检查点模型。
- 替换或修改 `pkg/vfs/upload` 的 `pending.jsonl`/`staging/`、上传发布协议、目录迁移、删除语义。
- 存储引擎选型（sqlite/bbolt 等）、`pkg/vfs/localstate` 生产包、磁盘格式迁移与不回退策略。
- 自动对账/自动重放、跨对象原子性、Task 生命周期改动。

## Decisions

### D1 记录位置与原子写

- 目录：`<state dir>/operations/`（`pkg/core.RuntimeLayout.StateDir` 下；该目录已在 `WritableDirectories` 中，受 ownerlock 覆盖）。Core 启动时 `MkdirAll(0700)`。
- 每次写尝试一个文件：`<operation-id>.json`；同目录临时文件 `.<id>.json.tmp-<rand>`，写入后 `f.Sync()`、`os.Rename`、再 `os.Open(dir).Sync()` 提交目录项。
- 记录一旦到终态（completed/applied/reconciliation_required）不可变；更新只发生在 `intent → attempt-started → result` 的生命周期内，通过替换文件完成。
- 不使用数据库/新依赖；单 owner 下无需文件锁，跨进程只靠 `operations/` 单写者前提。
- 旧版本不读取该目录；新增目录不属于现有磁盘格式，旧版本回退时这些记录被忽略（可能重复写一次，属已知回退限制）。

### D2 记录内容

```json
{
  "schema": 1,
  "operation_id": "...",
  "fingerprint": "sha256:...",
  "mount": "loc",
  "path": "/dir/file.txt",
  "kind": "mkdir|remove|rename|truncate|put|flush|create|write|copy",
  "intent": { "src": "...", "dst": "...", "size": 0, "expected": "..." },
  "state": "intent|started|completed|absent|reconciliation_required",
  "attempt_started": false,
  "created_at": "RFC3339Nano",
  "started_at": "...",
  "completed_at": "...",
  "result": { "status": "succeeded|failed", "code": "...", "response": {...} },
  "error": { "code": "outcome_unknown", "message": "..." }
}
```

约束：

- 不记录文件内容与凭据；`intent` 只保存判定所需的最小元数据（路径、大小、内容哈希、目标身份等）。
- `schema` 版本不支持时拒绝加载并暴露为 storage health 错误，不静默跳过。
- `response` 保存回放所需的响应体（当前数据面的 JSON 响应，大小有上限，例如 64 KiB）。

### D3 请求指纹与 ID

- Operation ID：`[A-Za-z0-9._-]{1,128}`，由客户端生成；写入口必须传递；服务端收到缺失 ID 时生成并把它放进响应头 `X-Qrypt-Operation-Id` 显式返回（老客户端因此无 durability 保证，但不会失败）。
- 指纹：对 `method + mount + path + kind + 规范化参数` 做 SHA-256；同 ID 异指纹 → 409 `operation_conflict`，不执行远端写。
- ID 不复用于不同意图；记录保留期内同 ID 重试必须使用原指纹。

### D4 在途与并发

- 收到写请求后先加载记录：
  - `completed` → 直接回放结果（响应头 `X-Qrypt-Operation-Replay: true`）。
  - `started`（本进程或其他进程在途；含本进程并发重复请求）→ 409 `operation_in_progress`，不发起第二次远端写；客户端稍后用同 ID 重试。
  - `reconciliation_required` → 409 `outcome_unknown`，附 operation ID；不自动重试。
  - `absent`/不存在 → 继续执行。
- 本进程内对同 ID 加 single-flight（按 ID 的内存互斥），保证并发请求最多一个进入远端调用。
- 只有成功或确定失败才写 `completed`；超时/断连写 `reconciliation_required` 并返回 `outcome_unknown`。

### D5 恢复分类

Core 启动或挂载打开时扫描未到终态记录（`intent`/`started`）：

- `intent` 且 `attempt_started=false`：可证明远端未被调用（崩溃发生在远端调用前）→ 标记 `absent`，允许同 ID 重试（重试视为首次执行）。
- `started`：按操作的后置条件检查远端事实：
  - `mkdir`：目标路径存在且是目录 → `applied`；否则 `unknown`（无法证明是否由本次创建）。
  - `remove(file)`：目标不存在 → `applied`；存在 → `unknown`。
  - `rename`：源不存在且目标存在 → `applied`；两者都存在或源存在 → `unknown`。
  - `truncate(size)`：目标大小等于 size → `applied`（大小相同可能是此前状态，保守记为 `unknown` 也可，选择 applied 并注释依据）；否则 `unknown`。
  - `put/flush`：目标内容哈希等于 intent 中记录的值 → `applied`；否则 `unknown`。
  - 检查无法执行（挂载未打开、驱动不可用）→ 保持 `started` 并下次重试，不误判。
- `applied`：写回 `completed` 结果，不重写远端；同 ID 重试回放。
- `unknown`：写 `reconciliation_required`，永不自动再写；`core ops` 可见，仅显式维护动作处理（本 change 只提供可见性与只读查询，自动 `reconcile` 留待后续）。
- 重复恢复必须幂等；恢复不改变实际远端效果。

### D6 恢复触发点

- Core 启动：在 control server 开始服务前加载并分类全部记录；挂载未就绪导致的“无法检查”保持 pending，不阻塞启动。
- 惰性挂载：mount 打开时对该 mount 的 pending 记录再跑一次恢复。
- 写请求命中记录时也会触发该 ID 的恢复检查（fail fast 前先尝试分类）。
- 不在请求路径上做全量扫描；按 ID/挂载惰性处理。

### D7 保留期与清理

- 终态记录保留 `operationRecordRetention = 7d`（常量，后续可配置），或在文件数超 `operationRecordMax = 100000` 时按 completed_at 淘汰最旧记录。
- `absent`、`reconciliation_required`、未完成记录永不自动清理。
- 清理在 Core 启动时执行一次（离请求路径），只删终态且超限记录；删除失败下次重试，不影响服务。

### D8 数据面契约与错误码

- 写 RPC（create/write/flush/mkdir/remove/rename/truncate/copy）接受 `X-Qrypt-Operation-Id`；成功响应回显 ID；回放响应带 `X-Qrypt-Operation-Replay: true`。
- 新稳定错误码（`pkg/control` 错误码 + HTTP 映射）：
  - `operation_conflict` → 409；
  - `operation_in_progress` → 409；
  - `outcome_unknown` → 409（附 operation ID）；
  - `operation_not_found` → 404（仅查询接口）。
- `pkg/control/fs.go` 不得在结果未知时返回 2xx；memo 命中仅作为快路径，但持久记录优先。
- `pkg/fsclient` 写方法在 ctx 无 ID 时生成 ID 并放进 context；重试逻辑使用同一 ID；错误映射把 `outcome_unknown` 暴露给 CLI/FUSE。

### D9 查询与 CLI

- `GET /v1/operations/{id}`（command server 本地 socket；HTTP 只读网关同样暴露只读查询）返回记录状态、结果、错误、时间戳；未知 ID → 404 `operation_not_found`。
- `qrypt core ops list [--pending] [--json]`：只读列表，默认排除 completed，`--pending` 只列 `reconciliation_required`/未完成。
- `qrypt core ops show <id>`：单条详情。
- `qrypt core status --json` 增加 `operations: {pending: N, reconciliation_required: N, ids: [...]}`（ID 数量有上限，例如前 20 条，避免状态膨胀）。
- 诊断接口（debug/probe）不暴露记录写入/删除；`core ops` 全部只读。

### D10 安全与限制

- operation ID 与指纹校验在 handler 入口完成；非法 ID → 400。
- 记录文件上限（例如 256 KiB/条），超限拒绝写入并报 storage error，不截断记录。
- 权限 0700/0600；不跟随符号链接；path 中的 mount 前缀解析失败 → 400，不落记录。
- 记录中不含凭据、文件内容或用户可识别明文；错误 message 截断。

### D11 边界与后续

- 记录层逻辑放 `pkg/control`（数据面同层，CommandServer 在 Core 进程内），Core 负责传入 state dir 与恢复/状态投影；不改 `pkg/vfs` 对外接口。
- 后续独立 change（不在本 change 内）再评估：事务账本替换 journal、对象身份/位置修订、存储引擎与 BREAKING 格式。此前 sqlite/Gate 0 设计已撤回，不在本 change 保留实现或依赖。

## Recovery Matrix（测试依据）

| 崩溃点 | 期望 |
|---|---|
| intent 写入后、远端调用前 | 重启分类 `absent`，同 ID 重试执行一次远端效果 |
| 远端调用中 | 重启分类 `unknown` 或按后置条件 `applied`；未知时同 ID 重试返回 `outcome_unknown`，无第二次远端写 |
| 远端成功后、result 写入前 | 重启按后置条件 `applied`；同 ID 回放，无第二次远端写 |
| result 写入后 | 重启加载 `completed`；同 ID 回放 |
| 同 ID 并发两次 | 只有一个进入远端调用，另一个 409 `operation_in_progress` |
| 同 ID 异指纹 | 409 `operation_conflict`，无远端写 |

## Testing

- 单元：记录原子写/重载/损坏拒绝、指纹、回放、冲突、在途、保留期清理、分类规则（伪 FSService）。
- 集成：真实 CommandServer + FSService stub + kill -9 子进程矩阵（扩展 `pkg/control/mutation_crash_test.go`）；覆盖 mkdir/remove(file)/rename/truncate/put。
- CLI：`core ops list/show`、`core status --json`、错误码映射与 i18n。
- 门禁：受影响包 `go test`/`-race`、`check-all.sh`；nightly 故障注入连续通过后记录基线。

## Resolved at P0

- 恢复分类的后置条件依赖 `FSService` 查询（Stat/哈希）。P0 以 mkdir/create/remove/rename/truncate/write/setmodtime/copy 的最小判定集实现；flush 等没有廉价后置条件的操作保持 `reconciliation_required`，不猜测。
- 旧版本回退时忽略 `operations/` 可能导致一次重复写。该限制已写入 `docs/for-user/cli.md` 的常驻 Core 章节。
