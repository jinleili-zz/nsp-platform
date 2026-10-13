---
name: nsp-use-saga
description: 使用 nsp-platform 的 saga 模块（github.com/jinleili-zz/nsp-platform/saga）。当需要 SAGA 分布式事务、跨多服务的长事务编排、自动补偿回滚、同步/异步步骤、轮询外部任务状态时使用。覆盖 NewEngine、Engine.Start/Submit/SubmitOnce/SubmitAndWait/Query、NewSaga/AddStep/Build、Step 定义（action/compensate/poll）、PostgresStore、saga.sql 建表。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 saga 模块

SAGA 分布式事务编排器：按步骤执行正向操作，失败时按反序自动执行补偿，支持同步/异步步骤与轮询。PostgreSQL 持久化、崩溃可恢复。import：`github.com/jinleili-zz/nsp-platform/saga`。

## 何时用 / 不用

- **用**：跨多服务长事务、每步有补偿语义、要自动回滚（如 下单→扣库存→扣款）。
- **不用**：单资源原子（用 `lock`）；纯异步无需事务（用 `taskqueue`）；步骤无法补偿（如发短信）。

## 核心 API（以代码为准）

**引擎**：`NewEngine(cfg *Config) (*Engine, error)`；配置默认值 `DefaultConfig()`。

**Engine 方法**
```go
Start(ctx) error                                            // 启动协调器/poller 后台任务（必调，否则事务永远 pending）
Stop() error
Submit(ctx, def *SagaDefinition) (txID string, error)        // 提交并立即返回
SubmitOnce(ctx, externalKey, def) (txID, error)              // 幂等：同 externalKey 不重复执行
SubmitAndWait(ctx, def) (txID, *TransactionStatus, error)    // 提交并阻塞等待终态
Query(ctx, txID) (*TransactionStatus, error)
Store() Store ; DB() *sql.DB
```

**定义（Builder）**
```go
def, err := saga.NewSaga("create-order").
    AddStep(saga.Step{
        Name: "扣减库存", Type: saga.StepTypeSync,
        ActionMethod: "POST", ActionURL: "http://stock/deduct", ActionPayload: map[string]any{"sku": "{tx.payload.sku}"},
        CompensateMethod: "POST", CompensateURL: "http://stock/restore",
    }).
    AddStep(saga.Step{
        Name: "异步发货", Type: saga.StepTypeAsync,
        ActionMethod: "POST", ActionURL: "http://ship/create",
        PollURL: "http://ship/status/{action_response.task_id}", // 异步步必须配齐 PollURL/PollSuccessPath/PollSuccessValue
        PollSuccessPath: "$.status", PollSuccessValue: "done", PollFailureValue: "failed",
        CompensateMethod: "POST", CompensateURL: "http://ship/cancel",
        MaxRetry: 5,
    }).
    WithTimeout(300).   // 整事务超时(秒)
    WithPayload(map[string]any{"order_id": "ORD-1"}).
    Build()
```

**Step 关键字段**：`Type`（`StepTypeSync` / `StepTypeAsync`）、`Action{Method,URL,Payload}`、`Compensate{Method,URL}`、`Poll{URL,SuccessPath,SuccessValue,FailureValue}`、`MaxRetry`。模板变量用 `{tx.payload.xxx}` / `{transaction.payload.xxx}` / `{action_response.xxx}`。

**Store**：`NewPostgresStore(db *sql.DB) *PostgresStore`。

**关键错误**：`ErrNoSteps`、`ErrStepMissingAction`（缺 ActionMethod/ActionURL）、`ErrStepMissingCompensate`（缺 CompensateMethod/CompensateURL）、`ErrAsyncStepMissingPollConfig`（异步步缺 PollURL/PollSuccessPath/PollSuccessValue）、`ErrTransactionNotFound`、`ErrTransactionFailed`、`ErrTransactionDisappeared`（SubmitAndWait 等待期间事务消失）、`ErrCompensationFailed`、`ErrSagaDefinitionConflict`。

## 标准接法

```go
// 1. 建表（一次性）：psql -f saga/migrations/saga.sql
//    表：saga_transactions / saga_steps / saga_poll_tasks
db, _ := sql.Open("pgx", dsn)
store := saga.NewPostgresStore(db)

engine, _ := saga.NewEngine(saga.DefaultConfig())  // 内含 store 注入方式见 docs
engine.Start(ctx)                                   // 关键：启动后台协调
defer engine.Stop()

def, _ := saga.NewSaga("create-order").AddStep(...).Build()
txID, _ := engine.Submit(ctx, def)                  // 或 SubmitAndWait 同步等终态
```

> 多实例部署：用 `SubmitOnce`（externalKey 幂等）+ 平台提供的 CAS 状态更新，避免多副本重复执行同一事务（详见 `docs/saga_multiple_instance.md`）。

## 常见坑

- **提交后一直 `pending` 不变 `running`**：漏了 `engine.Start(ctx)`；或 PG 连接异常；或没建 `saga_transactions` 表（跑 `saga/migrations/saga.sql`）。
- **异步步一直 `polling` 不结束**：`PollSuccessPath`/`PollSuccessValue` 与下游响应字段对不上；或 `PollFailureValue` 未配导致失败不识别。
- **补偿失败卡住**：补偿操作必须**幂等且可重入**（会被多次调用）；检查 `MaxRetry`。
- **多副本重复执行**：用了普通 `Submit` 而非 `SubmitOnce`，或状态更新没用 CAS（`UpdateTransactionStatusCAS`）。
- **`SubmitAndWait` 返回 `ErrTransactionDisappeared`**：等待期间事务被删/存储异常，查存储与事务生命周期。
- **下游需要鉴权**：saga 的 action/compensate/poll 出站请求可注入 AK/SK 签名（配置 `AuthAK`；空则不签名）。

## 深入

权威文档 `docs/saga.md`（表结构、状态机）、`docs/modules/saga.md`、`docs/saga_multiple_instance.md`；可运行示例 `examples/saga-demo/`。与 taskqueue 组合见 `nsp-use-taskqueue`；选型见 `nsp-platform`；排障见 `nsp-diagnose`。
