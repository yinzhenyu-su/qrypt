# Tasks

> 本 change 只有一个交付边界：P0 的 durable write operation 记录。切片/事务账本/存储引擎均不在本 change 内。

## 0. P0 durable write operation records

- [x] 0.1 修订 `docs/adr/0003-write-operations-are-durable-and-classified.md`：明确记录存储为 state 目录下的文件型 operation 记录（JSON + 原子 rename + fsync），不引入新依赖、不改变现有磁盘格式；事务账本、`pkg/vfs/localstate`、存储引擎选型与 BREAKING 迁移推迟到后续独立提案。
- [x] 0.2 扩展故障注入 harness：`pkg/control/mutation_crash_test.go` 覆盖 intent 落盘后、远端调用中、远端成功后、result 落盘前/后 kill -9 re-exec；对 mkdir/remove(file)/rename/truncate/put 先写失败测试，证明当前实现会重复执行或把未知结果当成功；0.3 落地后矩阵默认运行，崩溃注入只在 re-exec 子进程内启用。
- [x] 0.3 文件型 operation store（`pkg/control/operation_store.go`）：加载并校验 schema、原子写（tmp+fsync+rename+目录 fsync）、请求指纹、同 ID 回放、异指纹冲突、在途 single-flight、终态不可变、保留期与容量清理（`absent`/`reconciliation_required`/未完成永不自动清理）；单测覆盖原子性、损坏拒绝、并发、清理。
- [x] 0.4 写数据面接线：`pkg/control/fs.go` 写 handler 在远端调用前写 intent/开始标记、返回后写 result；结果未知时返回 `outcome_unknown` 并写 `reconciliation_required`，不得返回 2xx；`pkg/fsclient` 写调用生成并复用 operation ID，透传错误码。
- [x] 0.5 启动恢复与状态：Core 启动/惰性挂载打开时分类未完成记录（`applied`/`absent`/`unknown`，规则见 design D5）；记录加载/写入失败暴露 storage health 错误；`core status` 增加 `operations` 的 pending/reconciliation_required 计数与有界 ID 列表。
- [x] 0.6 查询与 CLI：`GET /v1/operations/{id}`（HTTP 只读网关等价入口）、`qrypt core ops list/show`（只读）、稳定错误码 `operation_conflict`/`operation_in_progress`/`outcome_unknown`/`operation_not_found`；补 i18n、帮助与文档。
- [x] 0.7 验收：崩溃矩阵无重复远端效果、未知结果不报成功、同 ID 重放、旧版本忽略 `operations/` 的限制写入文档；受影响包测试与 `scripts/ci/check-all.sh` 通过；崩溃矩阵已随 `pkg/control` 默认测试进入 fast/race/nightly 门禁，作为故障注入基线。

## Deferred（本 change 不做，后续单独提案）

- 用每挂载事务账本替换 `pending.jsonl`/`staging/`；对象身份/父关系/位置修订/上传代/内容检查点/远端引用模型；目录删除与迁移语义；`pkg/vfs/localstate`；存储引擎（sqlite/bbolt 等）选型与依赖；BREAKING 磁盘格式、迁移与不回退策略；mobile/AAR 与端到端 Flush 预算；21 项审查矩阵；`core ops reconcile` 自动对账与显式 apply/forget。
- 已撤回：Gate 0 storage spike（`scripts/dev/storage-spike/`、`.github/workflows/storage-spike.yaml`、`evidence/gate0-storage-spike.md`）、ADR-0004 与 localstate 生产包。
