# TaskQueue 使用指南

本文档对应当前仓库中的 `taskqueue` 实现：纯 broker 抽象 + `asynqbroker` 适配。

## 你能用它做什么

- 发布异步任务
- 消费任务
- 透传 trace
- 给任务附带元数据
- 指定 reply 队列
- 查询和管理队列内任务

## 你不能再用它做什么

- 提交 workflow
- 查询 workflow 状态
- 依赖 `TaskPayload` / `TaskResult`
- 使用 `HandleRaw`
- 使用仓库内置 RocketMQ 后端

## 核心模型

```go
type Task struct {
    Type     string
    Payload  []byte
    Queue    string
    Reply    *ReplySpec
    Priority Priority
    Metadata map[string]string
    Timeout  time.Duration
    MaxRetry *int
}
```

使用原则：

- `Payload` 直接放业务 JSON
- `Queue` 由业务自己决定
- `Reply` 为 `nil` 时表示 producer 不指定回复队列，由 consumer 按业务约定自行选择回复队列
- `Priority` 是保留字段，不会自动映射成队列
- `Timeout` 零值表示未设置，正值限制任务执行时间
- `MaxRetry` 为 `nil` 表示未设置，`ptr(0)` 表示不重试，负值会被钳制为 0

## 发布任务

```go
runtimeLog := logger.Platform().With("module", "mail-worker")

defaultMaxRetry := 3
broker := asynqbroker.NewBrokerWithConfig(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}, asynqbroker.BrokerConfig{
    Logger:          runtimeLog,
    DefaultTimeout:  30 * time.Second,
    DefaultMaxRetry: &defaultMaxRetry,
})
defer broker.Close()

body, _ := json.Marshal(map[string]any{
    "email": "user@example.com",
    "title": "welcome",
})

// Uses broker defaults (30s timeout, 3 retries)
info, err := broker.Publish(ctx, &taskqueue.Task{
    Type:    "email:send",
    Payload: body,
    Queue:   "mail:high",
    Reply:   &taskqueue.ReplySpec{Queue: "mail:callback"},
    Metadata: map[string]string{
        "tenant": "acme",
    },
})

// Per-task override: short timeout, no retry
noRetry := 0
_, _ = broker.Publish(ctx, &taskqueue.Task{
    Type:     "email:verify",
    Payload:  body,
    Queue:    "mail:high",
    Timeout:  5 * time.Second,
    MaxRetry: &noRetry,
})
```

## 消费任务

```go
consumer := asynqbroker.NewConsumer(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}, asynqbroker.ConsumerConfig{
    Concurrency:       4,
    TaskCheckInterval: 500 * time.Millisecond,
    Queues: map[string]int{
        "mail:high": 30,
        "mail:low":  10,
    },
    RuntimeLogger: runtimeLog,
})

consumer.Handle("email:send", func(ctx context.Context, task *taskqueue.Task) error {
    var payload struct {
        Email string `json:"email"`
        Title string `json:"title"`
    }
    if err := json.Unmarshal(task.Payload, &payload); err != nil {
        return err
    }

    // task.Reply / task.Metadata / trace 已恢复
    return nil
})
```

如果不显式提供 `RuntimeLogger` / `BrokerConfig.Logger` / `InspectorConfig.Logger`，`asynqbroker` 默认使用仓库 `logger.Platform()` 记录运行时日志；如果 `ConsumerConfig.Logger` 为空，asynq 框架日志也会默认桥接到仓库 `logger`。

`ConsumerConfig.TaskCheckInterval` 用于控制所有队列都空闲时，consumer 轮询新任务的间隔。`0` 或负值不会显式传给 asynq，保持其内部默认值 `1s`；正值会被限制在 `[200ms, 2s]` 范围内，越界时会自动钳制并通过运行时日志输出 warn。

## Timeout 与 MaxRetry

`BrokerConfig` 支持设置 Broker 实例级别的默认超时和重试次数：

- `DefaultTimeout`：Broker 级默认超时，零值表示不设置
- `DefaultMaxRetry`：Broker 级默认重试次数，`nil` 表示不设置

`Task` 上可以 per-task 覆盖：

- `Task.Timeout`：正值覆盖 Broker 默认
- `Task.MaxRetry`：非 `nil` 覆盖 Broker 默认

优先级链：`Task 字段 > BrokerConfig 默认 > asynq 内置默认（25 次 / 30min）`

## 限流（Rate Limiting）

对应 asynq [Rate Limiting wiki](https://github.com/hibiken/asynq/wiki/Rate-Limiting)。`ConsumerConfig` 暴露两个字段支持"任务处理限流"：

- `IsFailure func(error) bool`：判断 handler 返回的 error 是否算"失败"。返回 `false` 时任务**仍会重试，但 `retried` 计数不递增**，因而不会因重试次数耗尽被归档（进死信）。限流是"暂时拒绝"，不应算失败、不应被丢弃。零值 `nil` 时使用 asynq 默认（所有 error 都算失败）。
- `RetryDelayFunc asynq.RetryDelayFunc`：决定失败任务下次重试的延迟。零值 `nil` 时使用 asynq 默认的指数退避；可结合自定义 error 按需精确调度。

推荐做法：自定义 `RateLimitError`，在 handler 取不到令牌时返回它，并通过 `IsFailure` 把它排除在"失败"之外、通过 `RetryDelayFunc` 提取 `RetryIn`：

```go
type RateLimitError struct{ RetryIn time.Duration }

var limiter = rate.NewLimiter(rate.Limit(2), 3) // 2 events/sec, burst 3

consumer := asynqbroker.NewConsumer(opt, asynqbroker.ConsumerConfig{
    Concurrency: 4,
    Queues:      map[string]int{"mail:high": 1},
    // 限流 error 不算失败：避免任务因重试耗尽被归档
    IsFailure: func(err error) bool { return !IsRateLimitError(err) },
    // 按 RateLimitError.RetryIn 精确重试
    RetryDelayFunc: func(n int, err error, t *asynq.Task) time.Duration {
        var rle *RateLimitError
        if errors.As(err, &rle) {
            return rle.RetryIn
        }
        return asynq.DefaultRetryDelayFunc(n, err, t)
    },
})

consumer.Handle("email:send", func(ctx context.Context, task *taskqueue.Task) error {
    if !limiter.Allow() {
        return &RateLimitError{RetryIn: 500 * time.Millisecond}
    }
    // 处理任务
    return nil
})
```

`IsFailure` / `RetryDelayFunc` 零值（`nil`）时不改变 asynq 默认行为，对不使用限流的程序完全无影响（`NewConsumer` 仅在非 `nil` 时透传给 asynq）。

完整可运行示例（含"配置 vs 不配置 IsFailure"的对比演示）见 `examples/taskqueue-ratelimit-demo/`。

## Reply 约定

`ReplySpec` 只描述“回复到哪里”，不描述“回复内容长什么样”。

也就是说：

- reply 队列是平台约定
- reply 消息体仍由业务自己定义

推荐做法：

1. producer 发送任务时设置 `Reply`
2. worker 在 handler 内根据 `task.Reply` 再发布一条普通任务消息
3. producer 或其他服务消费 reply 队列

## Trace 与 Metadata

asynq 适配层会在需要时自动封装内部 envelope：

- 有 trace
- 有 `Reply`
- 有 `Metadata`

handler 拿到的 `task.Payload` 已经是业务原文，不需要自己解 `_v/_tid/_meta/_rto`。

## Priority 的现实语义

当前实现里，优先级真正由两部分决定：

1. 任务被发到了哪个队列
2. 消费端 `ConsumerConfig.Queues` 的权重配置

因此推荐做法是：

- 用 `Priority` 保持业务语义
- 用 `Queue` 决定实际路由

## Inspector

```go
inspector := asynqbroker.NewInspectorWithConfig(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"}, asynqbroker.InspectorConfig{
    Logger: runtimeLog,
})
defer inspector.Close()

stats, _ := inspector.GetQueueStats(ctx, "mail:high")

if tr, ok := inspector.(taskqueue.TaskReader); ok {
    detail, _ := tr.GetTaskInfo(ctx, "mail:high", "task-id")
    _ = detail
}
```

`TaskDetail.Payload` 是已解包后的业务 payload。

## 示例

当前仓库里与最新设计一致的示例：

- `examples/taskqueue-broker-demo/`
- `examples/taskqueue-priority-demo/`

其中：

- broker demo 展示 `ReplySpec` 回调队列的用法
- priority demo 展示队列权重和 `*taskqueue.Task` handler 签名
