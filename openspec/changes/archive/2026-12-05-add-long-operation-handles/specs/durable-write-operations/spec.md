## MODIFIED Requirements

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
