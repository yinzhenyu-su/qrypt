# durable-write-operations Specification

## Purpose
Give the resident Core one durable record per creating or destructive write operation, so a crash or an uncertain remote outcome can be classified as applied, absent or unknown without replaying a destructive write, and so clients can retry by operation ID without duplicating effects.

## Requirements

### Requirement: Mutation entry points carry operation IDs and expose unknown outcomes

创建型与破坏型写入口（`POST /v1/fs/upload` 的分块写、`mkdir`、`remove`、`rename`、`truncate`、`copy`、`setmodtime`）MUST 为每次写尝试使用稳定的 operation ID：客户端重试同一逻辑操作时 MUST 复用同一 ID；服务端收到缺失 ID 的写请求时 MUST 拒绝，或由入口生成并在响应中显式返回该 ID。服务端 MUST 能按 operation ID 查询该尝试的阶段与结果。远端结果无法判定时，响应 MUST 返回稳定错误码 `outcome_unknown`（或语义等价的稳定码）并附上 operation ID，MUST NOT 报告成功，MUST NOT 提供会自动重复破坏性操作的 action。分块写的成功后置条件是请求的 `path`、`offset` 与字节区间内容匹配；重试、恢复回放与对账 MUST 以该区间事实为准，而不是以进程内成功标志为准。异步长操作入口（`remove?async=true`、`copy?async=true`、`sync`）MUST 使用同一 operation ID 命名其持久 operation handle：handle MUST 在提交执行前持久化，执行任务的逐项结果 MUST 可从任务 journal 恢复，句柄 MUST NOT 在进入终态前报告成功；同一 ID 与同一请求指纹的重试 MUST 返回同一 handle。

#### Scenario: 同 ID 重试回放已记录结果

- **WHEN** 一个写请求以 operation ID `op-1` 成功完成，客户端用同一 ID 与同一请求重试
- **THEN** 服务端返回已记录的结果与回放标记
- **AND** 不再执行一次远端写

#### Scenario: 结果未知显式暴露

- **WHEN** 远端调用超时或连接中断，服务端无法判断操作是否已生效
- **THEN** 响应返回 `outcome_unknown` 与 operation ID
- **AND** 不返回 2xx，也不自动重试该破坏性操作

#### Scenario: 按 ID 查询

- **WHEN** 调用方按 operation ID 查询一个已完成、进行中或待对账的尝试
- **THEN** 服务端返回一致的阶段、结果或错误信息
- **AND** 未知 ID 返回可识别的 not-found

#### Scenario: 分块写按区间事实判定

- **WHEN** 分块写成功后进程在记录结果前崩溃，重启后对账按 `path`/`offset`/区间哈希检查
- **THEN** 区间内容匹配时记录收口为 applied 且不重写该块
- **AND** 区间内容不匹配或不可观测时保持 `reconciliation_required`，不自动重写

#### Scenario: 异步长操作以操作句柄为持久记录

- **WHEN** 客户端以 operation ID `op-2` 发起异步递归删除，Core 在首个执行任务提交前崩溃
- **THEN** 重启后按键查得同一 handle，而不是新建一次删除
- **AND** 句柄状态按可观察任务事实收敛或标记为 `interrupted`，不重复执行破坏性工作

### Requirement: Write operation records are durable and recoverable

每个创建型或破坏型写尝试 MUST 在调用远端前持久化 operation 记录（operation ID、请求指纹、目标路径、操作意图、成功后的可验证后置条件），并在远端返回后持久化结果；记录写入 MUST 具备原子性（临时文件 + fsync + rename + 目录 fsync），重启后 MUST 能加载。进程重启或 Core 重新成为 owner 后，未完成记录 MUST 按可验证的远端事实分类为 `applied`、`absent` 或 `unknown`；恢复判定 MUST NOT 依赖内存计数或进程内成功标志。只有 `applied`（后置条件成立）与 `absent`（可证明未生效）可以自动收口；`unknown` MUST 标记为 `reconciliation_required` 并保持可见，MUST NOT 自动重放破坏性步骤。同一 operation ID 的重试 MUST 返回已记录结果，MUST NOT 再次执行远端写；同一 ID 但请求指纹不同 MUST 返回冲突；同一 ID 在途时 MUST NOT 并发发起第二次远端写。状态目录的排他所有者（单 owner Core）是唯一判定与收口写入者。`reconciliation_required` 记录 MUST 只能经由显式的运维对账入口收口或放弃，对账 MUST NOT 重放远端写；被显式放弃的记录 MUST 变为可见的终态并保留审计信息，MUST NOT 被自动保留期清理。

#### Scenario: intent 后崩溃且未调用远端

- **WHEN** 进程在持久化 intent 后、调用远端前崩溃
- **AND** 记录显示远端调用尚未开始
- **THEN** 重启后该记录分类为 `absent`
- **AND** 同 ID 重试可以安全执行一次远端效果

#### Scenario: 远端成功但 result 未落盘

- **WHEN** 远端写成功，但进程在持久化 result 前崩溃
- **THEN** 重启后根据可验证后置条件分类为 `applied`
- **AND** 写回记录结果且不重复执行远端写，不产生第二份远端对象

#### Scenario: 无法证明的结果保持可见

- **WHEN** 远端超时或断连，后置条件也无法证明是否成立
- **THEN** 记录分类为 `unknown` 并标记 `reconciliation_required`
- **AND** 该记录对查询与 `core status` 可见，且不自动重试

#### Scenario: 客户端重试复用记录

- **WHEN** 客户端用已完成的 operation ID 重试
- **THEN** 服务端回放已记录结果，不执行远端写

#### Scenario: 多轮恢复幂等

- **WHEN** Core 对同一批未完成记录执行多次恢复
- **THEN** 分类结果与记录内容保持一致
- **AND** 不产生额外的远端效果

#### Scenario: 运维显式收口待对账记录

- **WHEN** 运维人员对 `reconciliation_required` 记录执行显式对账并确认后置条件成立
- **THEN** 记录收口为已完成并保留恢复说明
- **AND** 不执行远端写
