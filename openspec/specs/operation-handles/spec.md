# operation-handles Specification

## Purpose
为递归删除、递归复制、跨 mount 移动与同步这类长操作提供一个持久、可查询、可取消的客户端操作句柄，使任意客户端都能按 operation ID 观察进度、等待或取消，而不必阻塞在请求上或读取内部任务日志。

## Requirements

### Requirement: Long operations return a durable handle

创建型与破坏型长操作入口（至少 `remove` 的递归删除、`copy` 的递归复制，以及 Slice 2 的 `sync`）MUST 支持异步模式：客户端以 `async=true` 请求时，服务端 MUST 在开始执行前持久化一条 operation handle，并返回 `202` 与 `operation_id`、`state`。operation ID 来自请求的 `X-Qrypt-Operation-Id`；缺失时服务端 MUST 生成并在响应中返回。该 ID MUST 能通过同一查询入口读取。同一 operation ID 与同一请求指纹的重试 MUST 返回同一 handle，且 MUST NOT 创建第二批执行任务；同一 ID 但请求指纹不同 MUST 返回稳定冲突码。非异步请求 MUST 保持原有同步语义。

#### Scenario: 异步递归删除返回句柄

- **WHEN** 客户端以 `async=true` 请求递归删除
- **THEN** 服务端返回 `202` 与 `operation_id`、`state`
- **AND** 句柄立即可查询，工作在后台继续执行

#### Scenario: 同 ID 重试不重复执行

- **WHEN** 客户端用同一 operation ID 与同一请求指纹重试同一长操作
- **THEN** 服务端返回已存在的同一句柄
- **AND** 不创建第二批执行任务

#### Scenario: 同 ID 不同指纹冲突

- **WHEN** 客户端用已存在的 operation ID 提交不同路径或不同 kind 的请求
- **THEN** 服务端返回稳定冲突码
- **AND** 原句柄保持不变

### Requirement: Handles expose state, progress and partial outcomes

按 operation ID 查询 MUST 返回：`state`、`kind`、请求摘要、进度（完成项数、总项数、失败项数、字节数、当前路径、阶段、开始与更新时间）、结果摘要、错误以及关联执行任务的标识。`state` MUST 取 `queued`、`running`、`canceling`、`succeeded`、`partial_failed`、`failed`、`canceled`、`interrupted` 之一。多对象操作部分失败 MUST 报告 `partial_failed` 并给出逐项统计，MUST NOT 报告为成功。等待入口 MUST 在终态或调用方超时时返回；超时 MUST NOT 取消操作，MUST 返回可识别的超时响应与当前状态。未知 ID MUST 返回可识别的 not-found。执行任务明细超出保留期时，查询 MUST 仍返回终态摘要并显式标记明细不可用。

#### Scenario: 多任务聚合进度

- **WHEN** 一个批量操作共 10 项，其中 4 项完成、1 项失败、5 项在途
- **THEN** 查询返回 `items_done=4`、`items_failed=1`、`items_total=10`
- **AND** 运行中给出非空的当前路径

#### Scenario: 部分失败显式暴露

- **WHEN** 10 项中 8 项成功、2 项失败后操作结束
- **THEN** `state` 为 `partial_failed`
- **AND** 结果含成功/失败项统计，且不报告 `succeeded`

#### Scenario: 等待超时不影响操作

- **WHEN** 调用方等待该操作并在超时时间内未到终态
- **THEN** 响应返回超时标识与当前 `state`
- **AND** 操作继续执行，后续查询仍能看到进度

#### Scenario: 明细过期仍可查摘要

- **WHEN** 终态句柄仍保留，但其执行任务明细已被任务 journal 清理
- **THEN** 查询返回终态摘要与逐项统计
- **AND** 显式标记明细不可用

#### Scenario: 未知 ID

- **WHEN** 调用方按不存在的 operation ID 查询
- **THEN** 返回可识别的 not-found

### Requirement: Cancel stops work without rollback

取消入口 MUST 幂等。对非终态句柄，取消 MUST 停止尚未开始的项并尽可能中断在途项，将状态置为 `canceling` 并在收敛后置为 `canceled`；对已终态句柄，取消 MUST 返回当前终态且 MUST NOT 改变结果。取消 MUST NOT 回滚已经生效的远端效果；终态结果 MUST 把已生效、已跳过与已失败项计入部分统计，并说明取消造成的未完成项。取消 MUST NOT 删除已持久化的句柄，句柄保留至保留期结束。

#### Scenario: 取消运行中的操作

- **WHEN** 客户端在操作运行中取消
- **THEN** 状态从 `canceling` 收敛为 `canceled`
- **AND** 尚未开始的项不再启动，已生效效果保留

#### Scenario: 取消后的部分结果可见

- **WHEN** 操作因取消而结束
- **THEN** 结果包含成功、失败与已取消项的统计
- **AND** 查询持续返回 `canceled` 状态

#### Scenario: 重复取消幂等

- **WHEN** 客户端对已取消的句柄再次取消
- **THEN** 返回同一 `canceled` 句柄且不报错

#### Scenario: 终态句柄取消不变

- **WHEN** 客户端取消一个已成功的句柄
- **THEN** 返回原 `succeeded` 状态且结果不变

### Requirement: Handles survive Core restart without repeating destructive work

Core MUST 在启动时加载未终态句柄并按可观察事实恢复：执行任务已进入终态时，句柄 MUST 汇总其结果为对应终态；任务仍可恢复时，句柄 MUST 保持 `running` 并在收敛后更新；无法判定时 MUST 标记为 `interrupted` 且保持可见，MUST NOT 自动重放破坏性工作。对 `interrupted` 句柄，同 ID 重试 MUST 返回该句柄，而不是新建执行；显式恢复只允许通过该操作自身的 resume 入口（Slice 2 的 sync）或运维显式处理。恢复 MUST 幂等，多次重启 MUST NOT 产生额外的远端效果。

#### Scenario: 任务终态后重启

- **WHEN** Core 在执行任务已终态、但句柄结果尚未写入时被终止
- **THEN** 重启后句柄汇总任务结果为终态
- **AND** 不重新执行任何任务

#### Scenario: 无法判定时标记 interrupted

- **WHEN** 句柄既无可用执行任务、也无持久会话可用于判定
- **THEN** 句柄标记为 `interrupted` 且可查询
- **AND** 不自动重试破坏性工作

#### Scenario: 同 ID 重试返回 interrupted 句柄

- **WHEN** 客户端用同一 ID 重试一个 `interrupted` 句柄
- **THEN** 返回原句柄而非新建执行

### Requirement: Handles have bounded retention and a documented idempotency window

终态句柄 MUST 保留 7 天，或最多保留最近的 10,000 条终态记录（先到者清理）；未终态与 `interrupted` 句柄 MUST NOT 被自动清理。幂等窗口 MUST 等于保留期；超过保留期的同 ID 请求 MUST 被视为新操作，文档与查询响应 MUST 说明这一边界。清理 MUST NOT 影响任务 journal 的独立保留与 dismiss 语义；任务中心清理执行任务 MUST NOT 破坏仍保留的句柄查询。

#### Scenario: 终态过期清理

- **WHEN** 终态句柄超过 7 天
- **THEN** 该句柄被清理
- **AND** 非终态与 `interrupted` 句柄继续保留

#### Scenario: 超出条数上限清理

- **WHEN** 终态句柄超过 10,000 条
- **THEN** 最旧的终态句柄先被清理
- **AND** 未终态句柄不受影响

#### Scenario: 清理任务不破坏句柄查询

- **WHEN** 任务中心 dismiss 了执行任务
- **THEN** 仍保留的句柄查询继续返回终态摘要

### Requirement: Operation events stream

控制面 MUST 提供按 operation ID 订阅事件的能力，事件 MUST 携带单调递增序列，并支持从上一个序列继续读取或重新获取快照，使断线重连不丢失终态。终态事件 MUST 在句柄保留期内可获取。事件流 MUST NOT 成为唯一进度来源：任何时刻按 ID 查询都 MUST 返回完整当前快照。

#### Scenario: 单调序列与断线重连

- **WHEN** 客户端已收到序列 5 后断线重连并从序列 5 继续
- **THEN** 服务端从序列 6 起继续推送，不出现缺口

#### Scenario: 终态事件不丢失

- **WHEN** 操作在客户端断线期间进入终态
- **THEN** 重连后客户端能收到终态事件
- **AND** 快照查询同时返回终态

#### Scenario: 快照独立于事件流

- **WHEN** 事件流不可用
- **THEN** 按 ID 查询仍返回当前状态与进度

### Requirement: Core executes sync as a queryable long operation

同步入口 MUST 支持以 operation 句柄执行：`POST /v1/control/sync` 接收 source、destination 与既有标志，返回与删除/复制相同的异步句柄。第一版 MUST 限定两侧均为虚拟路径（VFS 到 VFS）；本地目录一侧 MUST 继续由 CLI 执行，并以稳定的 unsupported 错误说明该限制。执行 MUST 复用持久同步会话与文件锁；Core 重启后未完成的同步 MUST 恢复或明确报告 `interrupted`；取消 MUST 停止尚未开始的文件并保留已生效结果。`--dry-run` MUST 返回同步计划，且 MUST NOT 创建句柄或产生远端写。

#### Scenario: 同步返回句柄并有进度

- **WHEN** 客户端在两条虚拟路径之间以异步方式发起同步
- **THEN** 服务端返回 `202` 句柄
- **AND** 进度随文件与字节推进，最终进入 `succeeded`

#### Scenario: 中断后恢复

- **WHEN** Core 在同步过程中重启
- **THEN** 句柄保持 `running` 并在恢复后继续，或标记 `interrupted` 且标明可恢复
- **AND** 不重复写入已完成的文件

#### Scenario: 取消同步

- **WHEN** 客户端在同步运行中取消
- **THEN** 尚未开始的文件不再处理
- **AND** 结果报告已生效与未完成项的统计

#### Scenario: 本地路径不同步

- **WHEN** 请求的任一侧是本地目录
- **THEN** 返回稳定的 unsupported 错误且不创建句柄

#### Scenario: dry-run 不创建句柄

- **WHEN** 客户端以 dry-run 请求同步
- **THEN** 同步计划同步返回
- **AND** 不创建句柄、不产生远端写
