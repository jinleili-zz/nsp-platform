# Saga 事务级 LastError 语义优化设计

日期：2026-07-21
状态：已确认（用户审批通过）
范围：`saga` 包（coordinator / executor）、`examples/saga-demo`、相关文档与测试

## 1. 背景与问题

当前实现中，子步骤失败后事务级 `TransactionStatus.LastError` 的取值：

| 场景 | 事务终态 `LastError` | 写入位置 |
| --- | --- | --- |
| 正向失败，补偿全部成功 | `"compensation completed"` | `saga/coordinator.go:732` |
| 正向失败，存在补偿失败 | `"compensation partially failed, manual intervention required"` | `saga/coordinator.go:741` |

问题：

1. 补偿成功时，正向失败的真实原因被 `"compensation completed"` 覆盖，调用方（含 `SubmitAndWait` 返回的 err，`saga/engine.go:482-483`）从事务级拿不到失败原因，只能下钻 `status.Steps`。
2. 触发补偿时写入的 reason 质量不一致：同步步骤只写 `"step failed: <name>"`（`saga/coordinator.go:406`），异步步骤写 `step.LastError`（`saga/coordinator.go:603-607`）。
3. 补偿失败的 error 日志中 `error` 字段重复堆叠（`saga/executor.go:388` 的 `fmt.Errorf("%s: %w: %w", errMsg, ErrCompensationFailed, lastErr)`，`errMsg` 已含 `lastErr`）。

已验证：`examples/saga-demo` 的两个失败场景（正向失败+补偿成功 / 正向失败+补偿失败）可稳定复现上述行为。

## 2. 目标

1. 补偿全部成功时，事务终态 `LastError` 保留触发补偿的根因（正向失败步骤的定位+原因）。
2. 存在补偿失败时，事务终态 `LastError` 记录补偿失败信息，且保留可机器识别的固定前缀，供监控告警 grep。
3. demo 能直观演示上述两种场景的语义。
4. 不新增字段、不做 DB 迁移。

## 3. 方案选择

已对比三个方案：

- **方案 A（选定）：单字段语义重定义** — `LastError` 始终放"当前最值得调用方看的错误"。改动集中在 `coordinator.go`，零侵入。
- 方案 B：新增 `CompensationError` 专用字段 — 语义分离最干净，但需加列迁移并改动 `Transaction`/`TransactionStatus`/observer/sagactl 多处，成本过高，否。
- 方案 C：仅不覆盖触发原因 — 补偿失败时事务级拿不到补偿错误，不满足目标 2，否。

已知取舍（方案 A 下可接受）：`LastError` 单字段同一时刻只承载一种错误；"补偿是否成功"不再直接出现在事务级字段，需通过步骤状态（`compensated` vs `failed`）或 `compensation partially failed` 前缀判断。

## 4. 语义规则（新）

`executeCompensation` 收尾时：

- **补偿全部成功** → `LastError` 保持为触发补偿时写入的 reason（不再覆盖）。
- **存在补偿失败** → `LastError = "compensation partially failed: step[<index>] <name>: <第一个补偿失败的错误>"`。

触发补偿的 reason 统一升级（`triggerCompensation` 的各调用点）：

- 步骤失败（同步 `coordinator.go:406`、异步 `coordinator.go:603-607`）：
  `"step[<index>] <name> failed: <step.LastError>"`（异步路径 `step.LastError` 为空时回退 `"async step failed"`，保持现状）。
- 超时类触发（无失败步骤）：reason 保持超时文案不变（如 `errTransactionExecutionTimeout`）。在新规则下它会被保留为终态 `LastError`，语义自动正确。

### 新语义下两种场景的期望输出

场景 1（正向失败 + 补偿成功）：

```text
status.LastError = "step[1] 支付扣款 failed: HTTP 200: response code=\"4001\": ..."
err（SubmitAndWait） = transaction reached terminal failed state: step[1] 支付扣款 failed: HTTP 200: ...
```

场景 2（正向失败 + 补偿失败）：

```text
status.LastError = "compensation partially failed: step[0] 预占库存: compensation failed after 1 retries: ..."
```

## 5. 实现要点

### 5.1 `saga/coordinator.go`

- 步骤失败触发点（同步、异步两处）：reason 改为 `fmt.Sprintf("step[%d] %s failed: %s", step.Index, step.Name, step.LastError)`。
- `executeCompensation`：
  - 进入时从 store 重读事务（`GetTransaction`），取当前 `LastError` 作为触发原因 `reason`；重读失败时回退使用入参 `tx.LastError`（可能为空串，可接受）。
  - 补偿循环中记录第一个 `CompensateStep` 失败的步骤 `Index`/`Name` 与 err。
  - 收尾：
    - 全部成功 → `UpdateTransactionStatus(ctx, tx.ID, TxStatusFailed, reason)`（原样写回，保持根因）。
    - 有失败 → `UpdateTransactionStatus(ctx, tx.ID, TxStatusFailed, fmt.Sprintf("compensation partially failed: step[%d] %s: %v", idx, name, firstErr))`。

### 5.2 `saga/executor.go`

- `CompensateStep` 重试耗尽后的错误（`executor.go:388` 附近）改为单层包装，消除 `error` 字段重复堆叠：
  `fmt.Errorf("%s: %w", errMsg, ErrCompensationFailed)`（`errMsg` 已含 `lastErr` 文本；`errors.Is(err, ErrCompensationFailed)` 行为不变）。

### 5.3 不影响的行为

- 步骤级 `Step.LastError` 写入逻辑不变。
- `compensating` 中间态的 reason 仍随 CAS 写入（内容为升级后的触发原因）。
- `SubmitAndWait`、`ErrTransactionFailed` 哨兵包装逻辑不变（err 文本随 `LastError` 自动变好）。
- 无 DB schema 变更。

## 6. 边界情况

- **多个补偿都失败**：事务级只记录第一个失败（逆序补偿中最早发生），其余仍可从 `status.Steps` 查询。
- **超时触发补偿（无失败步骤）**：终态 `LastError` 为超时原因文案。
- **事务在补偿期间被恢复/重入**：收尾写入沿用现有 `UpdateTransactionStatus`（非 CAS），行为与现状一致，不引入新的并发语义。
- **reason 为空**（理论上不应出现）：全部成功时写回空串等价于现状无信息，不额外处理。

## 7. 测试

- `saga` 集成测试（需 `TEST_DSN`，参照 `saga/saga_integration_test.go` 现有模式）新增两个用例：
  1. 正向失败 + 补偿成功：断言事务终态 `LastError` 包含失败步骤名与正向错误内容，且不含 `"compensation completed"`。
  2. 正向失败 + 补偿失败（补偿端点返回非 0 code，`MaxRetry` 调小）：断言 `LastError` 以 `"compensation partially failed"` 开头且包含补偿错误内容。
- 现有测试 grep 确认未断言 `"compensation completed"` / `"compensation partially failed, manual intervention required"` 旧文案，无冲突。
- `executor.go` 错误链改动：补充或更新单测，断言 `errors.Is(err, ErrCompensationFailed)` 且错误文本不重复。

## 8. Demo 更新

`examples/saga-demo/main.go`（当前工作区已有两个失败场景的演示代码）：

- 更新场景注释中的预期 `LastError` 描述为新语义。
- 实跑验证两种场景输出符合第 4 节期望。

## 9. 文档同步（AGENTS.md 强制要求）

- `AGENTS.md`：Saga 模块"当前实现细节"中关于 `LastError` 语义的描述。
- `docs/saga.md`、`docs/modules/saga.md`、`saga/README.md`：错误语义/状态流转相关段落。
- 以代码实现为准，同步修正。

## 10. Git 流程

遵循仓库规范：新分支 `fix/saga-tx-lasterror-semantics`，提交后 `gh pr create` 合并到 `main`，不直接推 `main`。
