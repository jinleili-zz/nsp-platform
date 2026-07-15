# NSP Platform taskqueue 暴露 broker 无关的重试信息设计

> 给 `taskqueue` 包补上"重试信息"这一档翻译：在 broker 无关层（`taskqueue`）提供自有 context 访问器 `AttemptFromContext`，由 `asynqbroker` 在桥接时把 `asynq.GetRetryCount` / `asynq.GetMaxRetry` 的结果注入 ctx。业务 handler 用 `taskqueue.AttemptFromContext(ctx)` 即可拿到"本次是第几次重试 / 上限是多少"，**全程不 import asynq**，保持 broker 可切换。

## 背景

`taskqueue` 包是对消息队列（当前实现为 asynq）的 broker 无关抽象：业务 handler 签名是 `func(ctx context.Context, t *taskqueue.Task) error`，只依赖 `taskqueue` 包，不碰 asynq。`asynqbroker` 是翻译官——桥接时把 `asynq.Task` 重建为 `taskqueue.Task`（解包 payload、还原 Reply/Metadata、恢复 trace）。

但平台**尚未翻译重试信息**。asynq 原生在 handler 的 ctx 里带上了 `RetryCount` / `MaxRetry`（经 `asynq.GetRetryCount` / `asynq.GetMaxRetry` 取），而 `taskqueue` 没有对应的 broker 无关访问器。结果：业务若想在 handler 里根据"第几次重试"做决策（如"只在最后一次尝试才走昂贵兜底"），今天只能自己 `import asynq` 直接调——这就绕过了抽象、把业务和 asynq 死绑，违背 `BROKER_SWITCHING.md` 声明的 broker 可切换目标。

本设计补上这档翻译。

## 目标

- 业务 handler 能以 **broker 无关**方式从 ctx 取到本次任务的重试次数与重试上限。
- `taskqueue` 包**不新增对 asynq 的依赖**（asynq 的调用封在 `asynqbroker` 内）。
- 访问器返回 **struct**，便于后续扩展更多执行期信息而不破坏调用方签名。
- 完全**向后兼容**：纯新增，不改现有签名，现有 handler / 测试零影响。

## 非目标

- **不**把重试信息放进 `taskqueue.Task` 结构体（采用 context 访问器方案；理由见「设计决策」）。
- **不**改变 asynq 既有的重试 / 归档行为——本设计只"读"不"写"。
- **不**为非 asynq 的 broker 提供实现（当前仓库只有 asynqbroker；新 broker 的注入义务写入 `BROKER_SWITCHING.md` 契约）。
- **不**暴露除 `RetryCount` / `MaxRetry` 之外的字段（YAGNI；struct 预留扩展空间，但现阶段只填这两项）。

## 设计决策

| 决策项 | 选择 | 说明 |
|--------|------|------|
| 暴露方式 | **context 访问器**（非 Task 字段） | 重试信息是"执行期元数据"，与 trace 同属；走 ctx 形成统一心智模型；避免给已混合发布/消费字段的 `Task` 再加消费侧字段 |
| asynq 调用归属 | **asynqbroker**（非 taskqueue） | `taskqueue` 不 import asynq；翻译在 broker 实现层完成，broker 无关层只暴露自有 key + 访问器 |
| 返回类型 | **struct `AttemptInfo`** | 后续加字段（deadline、queue 等）不破坏调用方签名 |
| 暴露内容 | `RetryCount` + `MaxRetry` | 满足"被 retry 了几次"，且能判断"最后一次尝试"；两者 asynq ctx 里现成 |
| 语义 | `RetryCount` **0-based** | 直接对齐 `asynq.GetRetryCount`（0 = 首次执行），翻译零转换、无 off-by-one |
| key 类型 | 私有 `struct{}` | 同 `trace.traceContextKey`，避免 context key 冲突 |
| `ok` 语义 | `bool` 表示信息是否已知 | `false` = 未注入或 broker 未履行注入契约；此时重试次数与上限均未知，handler 必须显式选择降级策略 |

### 为什么是 context 访问器而非 Task 字段

- **概念划分干净**：`Task` = 任务静态定义（类型 / payload / queue / reply），ctx = 本次执行的运行时信息（trace / 重试）。重试次数是执行元数据，归 ctx 一类，与 `trace.TraceFromContext` 同属。
- **统一心智模型**：仓库已有"从 ctx 取执行期信息"的范式（trace），重试信息沿用同一范式，开发者无需区分"这个从 task 取、那个从 ctx 取"。
- **不动重要结构体**：`Task` 已混合发布侧（`MaxRetry *int`）与消费侧（`Queue`）字段，再加消费侧字段会加重其职责负担；context 访问器不影响 `Task`。
- 代价小：三个小件（私有 key + `ContextWithAttempt` + `AttemptFromContext`），trace 已验证过这套范式能跑。

## 模块结构

新增一个文件，`asynqbroker` 做一处桥接注入：

```text
taskqueue/
  attempt.go          ← 新增：AttemptInfo + ContextWithAttempt + AttemptFromContext（约 30 行，不 import asynq）
  attempt_test.go     ← 新增：访问器往返 / ok=false 单测
taskqueue/asynqbroker/
  consumer.go         ← 改：桥接时注入 AttemptInfo（约 +5 行）
  broker_consumer_test.go ← 加：重试翻译断言用例
```

## 新增 API（`taskqueue/attempt.go`）

```go
package taskqueue

import "context"

// attemptCtxKey 是私有 context key 类型，避免冲突（同 trace 范式）。
type attemptCtxKey struct{}

// AttemptInfo 描述本次任务执行的尝试信息。
type AttemptInfo struct {
    // RetryCount 是任务已重试的次数；0 表示首次执行（对齐 asynq.GetRetryCount，0-based）。
    RetryCount int
    // MaxRetry 是允许的最大重试次数（对齐 asynq.GetMaxRetry）。
    MaxRetry int
}

// ContextWithAttempt 把尝试信息注入 ctx。
// 供 broker 实现（如 asynqbroker）在桥接时调用；业务一般不直接使用。
func ContextWithAttempt(ctx context.Context, info AttemptInfo) context.Context {
    return context.WithValue(ctx, attemptCtxKey{}, info)
}

// AttemptFromContext 从 ctx 取出尝试信息，供业务 handler 调用。
// ok=false 表示 ctx 里没有可靠的尝试信息（如单测直接调用 handler，或 broker 未注入）。
// 此时 RetryCount 与 MaxRetry 均未知，调用方不应把返回的零值解释为首次执行。
func AttemptFromContext(ctx context.Context) (AttemptInfo, bool) {
    info, ok := ctx.Value(attemptCtxKey{}).(AttemptInfo)
    return info, ok
}
```

## asynqbroker 桥接注入（`consumer.go`）

在现有桥接的 `injectTraceFromMetadata` 之后、调用 handler 之前注入（`consumer.go:99` 附近）：

```go
ctx = injectTraceFromMetadata(ctx, traceMeta)

// 把 asynq 的重试信息翻译进 taskqueue 自有访问器
if retry, ok := asynq.GetRetryCount(ctx); ok {
    max, _ := asynq.GetMaxRetry(ctx)
    ctx = taskqueue.ContextWithAttempt(ctx, taskqueue.AttemptInfo{
        RetryCount: retry,
        MaxRetry:   max,
    })
}
```

通过 `Consumer.Start` 正常消费时，asynq processor 会先把单一 `taskMetadata` 注入 handler ctx，`GetRetryCount` 与 `GetMaxRetry` 都从该 metadata 读取，因此二者会同时存在。防御性地，若桥接收到的不是 processor 创建的 ctx（例如测试直接调用 `ServeMux.ProcessTask(context.Background(), task)`），`GetRetryCount` 会返回 `ok=false`，此时不注入 → `AttemptFromContext` 返回 `ok=false`。

## 语义说明

- **`RetryCount`（0-based）**：`0` = 首次执行（尚未重试）；`1` = 第 1 次重试（第 2 次尝试）。与 `asynq.GetRetryCount` 完全一致，翻译时原样塞、无 +/-1。想要"第几次尝试" = `RetryCount + 1`。
- **`MaxRetry`**：允许的最大重试次数，与 `asynq.GetMaxRetry` 一致。
- **判断"最后一次尝试"**：当 `RetryCount >= MaxRetry` 时，本次为最后一次尝试——再失败 asynq 会归档、不再重试。常用于"只在最后一次才走昂贵兜底 / 告警"，避免在还有重试配额时浪费资源。
- **`ok=false` 表示未知**：不能据此判断是首次还是最后一次尝试，也不能把零值 `AttemptInfo{}` 当作 `RetryCount=0, MaxRetry=0` 的真实信息。符合 `BROKER_SWITCHING.md` 契约的 broker 应始终注入；缺失时由业务根据风险选择“避免漏执行”或“避免提前执行”，并记录契约异常。

## 业务侧用法

```go
consumer.Handle("email:send", func(ctx context.Context, task *taskqueue.Task) error {
    info, ok := taskqueue.AttemptFromContext(ctx)

    // 本例选择“不能漏告警”：元数据未知时保守地执行兜底。
    // 兜底逻辑必须幂等，因为 broker 违约时可能在非末次尝试提前或重复执行。
    shouldFallback := !ok || info.RetryCount >= info.MaxRetry
    if shouldFallback {
        // 最后一次尝试（或 attempt 信息未知）时执行兜底 / 告警
    }
    // ... 正常处理 task.Payload（已解包）
    return nil
})
```

上述 `!ok` 分支是业务策略，不是访问器定义的“最后一次”语义。如果业务要求“绝不能提前执行昂贵操作”，应仅在 `ok && info.RetryCount >= info.MaxRetry` 时执行，同时把 `ok=false` 作为 broker 契约异常上报或返回错误；这种策略可能在元数据缺失时漏掉最终兜底，调用方需明确接受该取舍。

## 向后兼容

- **纯新增**：新文件 + ctx 多注入一个值。不改任何现有签名，现有 handler / 测试零影响。
- **缺失信息不伪造语义**：未注入时返回零值与 `ok=false`；现有 handler 不读取新值，因此保持兼容。新 handler 必须检查 `ok`，不能把缺失信息静默解释为首次执行。

## 文档同步

依据 `AGENTS.md`「文档维护要求」与 `BROKER_SWITCHING.md` 的接口契约，实现时须同步：

- `taskqueue/BROKER_SWITCHING.md`：消费侧"必须恢复"清单加一条——**ctx 中要能恢复 attempt 信息**（新 broker 实现需在桥接时调 `taskqueue.ContextWithAttempt` 注入，从各自 broker API 取值）。
- `taskqueue/GUIDE.md`：补一段"在 handler 里取重试次数"的用法示例。
- `AGENTS.md`：若列有 taskqueue 导出 API 清单，补 `AttemptInfo` / `ContextWithAttempt` / `AttemptFromContext`。

## 测试策略

**`taskqueue/attempt_test.go`**：

- `ContextWithAttempt` → `AttemptFromContext` 往返：`RetryCount` / `MaxRetry` 正确取回。
- 未注入的普通 ctx → `ok == false`。

**`asynqbroker/broker_consumer_test.go` 加用例**：

- 该翻译测试必须走真实 processor 路径：用现有 `newMiniredis` 启动 `Consumer.Start`，通过 `Broker.Publish` 发布带明确 `MaxRetry` 的任务，再在 handler 中读取 `AttemptFromContext`。
- 不得沿用 `consumer.mux.ProcessTask(context.Background(), asynq.NewTask(...))` 直调方式验证正向注入；`ServeMux.ProcessTask` 只透传调用方 ctx，不会创建 asynq `taskMetadata`，此路径预期得到 `ok=false`。
- handler 首次执行时断言 `ok=true`、`RetryCount=0`、`MaxRetry` 与任务配置一致，然后返回 error。
- 等待 Inspector 观察到任务进入 retry 状态后，调用 `Inspector.RunTask` 将它立即提升为 pending，避免等待 asynq 默认的随机退避；第二次执行断言 `ok=true`、`RetryCount=1`、`MaxRetry` 不变，并返回 nil 结束任务。
- 真实 server 测试同时覆盖“asynq 元数据 → taskqueue 自有 context”的桥接；`attempt_test.go` 只负责访问器自身的注入/读取与缺失行为，不能替代该集成测试。

## 依赖

- `taskqueue` 包仅用 Go 标准库 `context`，**不新增任何依赖**（不 import asynq）。
- `asynqbroker` 复用已有的 `github.com/hibiken/asynq`（`GetRetryCount` / `GetMaxRetry`），不引入新依赖。

## 限制

- 当前仅 `asynqbroker` 注入 attempt 信息；将来换新 broker 时，需由该 broker 实现自行调 `taskqueue.ContextWithAttempt` 注入（义务写入 `BROKER_SWITCHING.md`）。新 broker 未实现时，handler 拿到 `ok=false`，表示信息未知，必须按业务风险显式降级。
- `AttemptInfo` 字段集后续可能扩展（如 `Deadline` / `Queue`）；因返回 struct，加字段不破坏调用方签名。
- 本设计只读不写——不提供"从 handler 改变剩余重试次数"的能力（那属于 asynq 的 `asynq.SkipRetry` / `asynq.ForceRetry` 等另一类 API，超出本次范围）。

---

*设计日期：2026-07-10*
*状态：待实现*
