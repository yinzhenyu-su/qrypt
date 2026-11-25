# Proposal

## Why

VFS 写操作已经统一经单 owner Core 的数据面执行，但幂等性目前只由 `pkg/control` 的进程内 `operationMemo`（10 分钟 TTL、最多 1024 条）提供：Core 崩溃或重启后记录全部丢失，同一写请求重试可能再次执行（重复 `mkdir`、重复删除、覆盖/改名两次），超时与断连的结果也无法判定，handler 在结果未知时仍可能返回成功或普通失败。

完整方案（用每挂载嵌入式事务账本替换 `pending.jsonl`、持久化对象身份/位置修订/上传代/内容检查点）确实能覆盖已复现的 journal 缺陷，但它要求引入存储引擎、改变磁盘布局并对旧版本不兼容，成本与本阶段要拿到的收益（写入口可安全重试、未知结果显式可见）不匹配。因此本 change 收敛为：

- 先交付与存储引擎无关的**持久 operation 记录**，让写入口具备跨重启幂等与可分类恢复；
- 不改 `pkg/vfs/upload` 的 journal、不改变现有磁盘格式、不引入新依赖、不做 BREAKING 迁移；
- 事务账本与对象身份模型推迟到后续独立 change，在证明 P0 收益后重新评估存储引擎与迁移策略。

## What Changes

- 在 Core state 目录新增 `operations/`：每次写尝试一个 JSON 记录，按 `intent → remote → result` 三段推进；写入使用同目录临时文件 + fsync + rename + 目录 fsync，结果记录不可变。该目录是新增的，不替换 `pending.jsonl`/`staging/`，旧版本不读取它。
- 写 RPC 使用稳定 operation ID（沿用 `X-Qrypt-Operation-Id`）：同 ID 且同请求指纹只回放已记录结果、不重复写远端；同 ID 不同指纹返回冲突；同 ID 在途时拒绝并发第二次远端写；ID 不复用于不同意图。缺失 ID 时由入口生成并在响应中显式返回。
- 结果分类：远端返回后持久化 result；超时/断连等无法判定时返回稳定错误码 `outcome_unknown` 并附 operation ID，不报成功、不自动重试破坏性步骤。Core 重启扫描未完成记录，按可验证的后置条件分类 `applied` / `absent` / `unknown`：`applied` 回放记录、不重写；`absent` 允许同 ID 重试；`unknown` 标 `reconciliation_required` 并保持可见，只能由显式维护动作处理。
- 可观测与查询：按 ID 查询 operation（`GET /v1/operations/{id}` 或等价只读入口）、`core ops list/show`、`core status` 暴露待对账计数与 ID。
- 明确不做：事务账本、对象身份/位置修订/上传代/内容检查点模型，替换 `pkg/vfs/upload` journal，sqlite 或任何存储引擎，BREAKING 磁盘格式与迁移，自动对账/自动重放。这些在后续 change 中单独提案。
- 撤回此前方向：删除 Gate 0 sqlite spike（`scripts/dev/storage-spike/`、`.github/workflows/storage-spike.yaml`、`evidence/gate0-storage-spike.md`）与相关任务；ADR-0003 的存储决定改为“本阶段文件型 operation 记录，存储引擎选型推迟”；不保留 ADR-0004/localstate 生产包。
- 协议只增加 durability 所需子集：写操作强制/回显 operation ID、operation 查询、`outcome_unknown` 及冲突/在途错误码；分页、批量、流式与整库对账不并入本 change。

## Capabilities

### New Capabilities

- `durable-write-operations`: 写操作的持久身份、幂等回放、unknown 结果分类与对账可见性。

### Modified Capabilities

（无。写入口签名与现有 Task/公开错误码保持兼容，不修改 `task-api` 等既有 capability。）

## Impact

- `pkg/control`：`operation.go` 的进程内 memo 降级为快路径；`fs.go` 写 handler 接入记录存储，处理回放、冲突、在途与 `outcome_unknown`；新增只读查询路由。
- `pkg/core`：启动/挂载打开时恢复扫描与分类（惰性挂载不阻塞启动）；`core status` 暴露待对账计数；数据面写契约与 Core 一起接线。
- `pkg/fsclient`：写调用生成并复用 operation ID、透传错误码；`internal/httpapi` 转发 operation ID 与错误码。
- `internal/cli`：`core ops list/show`、`core status` 输出、i18n 与命令文档。
- `pkg/control/mutation_crash_test.go`：扩展现有 opt-in harness 到 intent/result 崩溃点（intent 落盘后、远端调用中、远端成功后、result 落盘前/后）。
- 不涉及 `pkg/vfs/upload`、驱动、FUSE 布局、读缓存、`pending.jsonl`/`staging/` 磁盘格式；无新增模块依赖；旧版本可继续运行于同一 state 目录（只是不写 `operations/`）。
- 文档：修订 `docs/adr/0003-write-operations-are-durable-and-classified.md`；实现落地后补 `docs/for-developer/architecture.md`、CLI 文档与恢复说明。
