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

- `Payload` 直接放业务 JSON；`nil`、空字节切片 `[]byte{}` 与普通字节均可正常封装和解包
- `Queue` 由业务自己决定
- `Reply` 为 `nil` 时表示 producer 不指定回复队列，由 consumer 按业务约定自行选择回复队列
- `Priority` 是保留字段，不会自动映射成队列
- `Timeout` 零值表示未设置（继承 `BrokerConfig.DefaultTimeout`），最终生效的正值会按秒向上取整并输出 warn 日志
- `MaxRetry` 为 `nil` 表示未设置，`ptr(0)` 表示不重试（首次出错即归档），负值会被钳制为 0

## 发布任务

```go
runtimeLog := logger.Platform().With("module", "mail-worker")

defaultMaxRetry := 3
broker := asynqbroker.NewBrokerWithConfig(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR")}, asynqbroker.BrokerConfig{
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
consumer := asynqbroker.NewConsumer(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR")}, asynqbroker.ConsumerConfig{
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

## 发布端 Redis 建连重试

`NewBroker` 和 `NewBrokerWithConfig` 对标准单机和 Cluster 的普通 TCP 连接默认启用快速重连。任务下发和回调共用这套策略。连接池能复用已有连接时不拨号。Consumer、Inspector 和锁客户端保持各自的行为。

| 配置 | 零值 | 正值 | 负值 |
| --- | --- | --- | --- |
| `BrokerConfig.DialAttemptTimeout` | 单次 1 秒 | 限制一次 DNS 解析和 TCP 建连的总时间 | 关闭增强，原样使用 Redis 选项 |
| Redis 选项的 `DialTimeout` | 启用增强时一轮 3 秒 | 保留指定的建连预算 | 原样使用 Redis 选项 |

同一轮内的尝试和退避共享时间预算。go-redis v9.17.3 默认最多拨号 5 次，失败间隔 100ms。持续丢包时，默认配置下可能在约 0、1.1、2.2 秒尝试。剩余预算不足时会提前结束。多节点、池等待、命令重试和读写都可能增加耗时，**3 秒并非一次 Publish 的总时限**。直接配置较短的整轮超时可能只够拨号一次。

同一 Broker 的并发拨号共享解析器。DNS 超时且拨号上下文仍有效时，Broker 至多每个单次拨号时长更换一次解析器，让后续拨号有机会发起新查询。系统缓存、cgo 和并发合并会影响实际报文数量。降低单次上限可能加大 DNS 压力，也可能中断正常的慢连接。

长时间故障时，go-redis 连接池在累计拨号失败达到池大小后可能直接返回上次错误，直到后台探测成功。DNS 恢复后仍可能有短暂失败，之前发布失败的消息不会自动补发。

TLS、Sentinel、Unix socket、自定义 `RedisConnOpt` 以及设置了 `net.DefaultResolver.Dial` 的进程使用原配置。需要回退时设置 `BrokerConfig{DialAttemptTimeout: -1}` 并重建 Broker。升级前请将未命名的 BrokerConfig 字面量改成带字段名的写法。

每次 `Publish` 仍只调用一次 `EnqueueContext`。底层可能重试 Redis 命令，写入后丢失响应时任务可能已经入队。不要因超时或 EOF 直接重发非幂等任务。任务执行重试仍由 `MaxRetry` 和 `DefaultMaxRetry` 控制。

## Timeout 与 MaxRetry

`BrokerConfig` 支持设置 Broker 实例级别的默认超时和重试次数：

- `DefaultTimeout`：Broker 级默认超时，零值表示不设置
- `DefaultMaxRetry`：Broker 级默认重试次数，`nil` 表示不设置

`Task` 上可以 per-task 覆盖：

- `Task.Timeout`：正值覆盖 Broker 默认；零值（或负值）继承 Broker 默认
- `Task.MaxRetry`：非 `nil` 覆盖 Broker 默认

优先级链：`Task 字段 > BrokerConfig 默认 > asynq 内置默认（25 次 / 30min）`

### 超时精度与取整规则

asynq v0.26.0 在入队时以整数秒存储 `Timeout`（`int64(timeout.Seconds())`），若直接传入亚秒时长会被截断为 `0`，进而退回 asynq 内置的 30 分钟默认超时。为避免这一偏差，`Broker.Publish` 会对**最终生效的正值时长**统一处理：

- **按秒向上取整**：`500ms -> 1s`、`1.5s -> 2s`；恰好为整秒时不做调整。
- **Warn 日志**：发生向上取整或上限钳制时，输出 `task timeout rounded up to whole seconds`（包含 `original` 与 `effective` 字段）。
- **零值继承**：`Task.Timeout == 0` 时继承 `BrokerConfig.DefaultTimeout`；两者都为 `0` 时不传 `asynq.Timeout`，使用 asynq 默认 `30min`。
- **防溢出**：超过 `time.Duration` 可表达的最大整秒数（`9223372036s`）时，钳制到该最大值，避免 asynq 计算 deadline 时 `time.Duration(seconds) * time.Second` 溢出为负数。
- **实际 deadline**：handler 中 `ctx.Deadline()` 从 worker 开始执行该任务时起算，因此 `time.Until(deadline)` 会略小于取整后的秒数（扣除出队与调度耗时），但不会退回 30 分钟或被截短。

## 限流（Rate Limiting）

对应 asynq [Rate Limiting wiki](https://github.com/hibiken/asynq/wiki/Rate-Limiting)。`ConsumerConfig` 原样透传 asynq 的两个字段支持"任务处理限流"，适配层不会另行投递新消息或改变 asynq 原生重试状态机：

- `IsFailure func(error) bool`：判断 handler 返回的 error 是否消耗一次重试预算。**前提是当前仍有剩余重试预算（`task.Retried < task.MaxRetry`）**：
  - 返回 `false`：任务进入 `retry` 等待再次执行，但 `retried` 计数**不递增**（不消耗重试预算）。
  - 返回 `true`：任务进入 `retry`，且 `retried` 计数加 `1`。
  - **初始预算为零（`MaxRetry=0`）**：首次返回任何 error 都会立即归档（`failed`，`retried=0`），**不会调用 `IsFailure`**。
  - **最后一次尝试 / 预算刚好耗尽（`task.Retried >= task.MaxRetry`）**：asynq 优先判断预算耗尽并直接归档，**不会调用 `IsFailure`**。例如 `MaxRetry=1` 时，首次普通失败使 `retried` 变为 `1`，第二次（最后一次重试）即使返回限流错误也会直接归档。
  - 零值 `nil` 时使用 asynq 默认（所有 error 都算失败）。
- `RetryDelayFunc asynq.RetryDelayFunc`：决定失败任务下次重试的延迟。零值 `nil` 时使用 asynq 默认的指数退避；可结合自定义 error 按需精确调度。到期任务由 asynq forwarder 按 `DelayedTaskCheckInterval`（默认 5s）转回 `pending`。

因此，`IsFailure` 返回 `false` 只能保证"在仍有重试预算时限流不消耗预算"，**不能保证任务永不归档**。如果业务要求限流任务绝不进入死信，应在业务层单独设计延迟调度与幂等处理，而不是依赖 `IsFailure` 或静默改变普通失败的重试语义。

推荐做法：自定义 `RateLimitError`，在 handler 取不到令牌时返回它，并通过 `IsFailure` 把它排除在"消耗预算的失败"之外、通过 `RetryDelayFunc` 提取 `RetryIn`，同时将 `MaxRetry` 设置为合理上限以兜底真实故障：

```go
type RateLimitError struct{ RetryIn time.Duration }

var limiter = rate.NewLimiter(rate.Limit(2), 3) // 2 events/sec, burst 3

consumer := asynqbroker.NewConsumer(opt, asynqbroker.ConsumerConfig{
    Concurrency: 4,
    Queues:      map[string]int{"mail:high": 1},
    // 有剩余预算时，限流 error 不消耗 retried 计数；
    // 注意：MaxRetry=0 或最后一次尝试预算耗尽时，asynq 仍会直接归档。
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

envelope 对空载荷与旧消息的兼容约定：

- 当 `Task.Payload == nil` 时，envelope 中编码为 `"payload": null`；解包（包括 `Consumer` 与 `Inspector` 的 `TaskDetail.Payload`）会还原为 `nil`，同时保留 `Reply`、`Metadata` 和 trace。
- 当 `Task.Payload` 为 `[]byte{}` 时，解包还原为空字节切片（长度 `0`）。
- 解包会区分**显式 `null`** 与**缺少 `payload` 字段**：只有同时包含合法 `_v: 1`、非空 `_smpl` 和 `payload` 键的消息才按 envelope 解析；缺少任一必需字段、版本不匹配或格式非法的旧消息/原始 JSON 均原样透传，不会丢失业务数据。
- 空载荷封套还须包含追踪、回复或元数据中的至少一项，且只允许 v1 已知字段。发布时，若原始业务数据本身能被识别为封套，SDK 会额外封装一层。消费端和 Inspector 只解包一次。已入队且与合法封套完全相同的原始消息无法自动区分。

## Priority 的现实语义

当前实现里，优先级真正由两部分决定：

1. 任务被发到了哪个队列
2. 消费端 `ConsumerConfig.Queues` 的权重配置

因此推荐做法是：

- 用 `Priority` 保持业务语义
- 用 `Queue` 决定实际路由

## Inspector

```go
inspector := asynqbroker.NewInspectorWithConfig(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR")}, asynqbroker.InspectorConfig{
    Logger: runtimeLog,
})
defer inspector.Close()

stats, _ := inspector.GetQueueStats(ctx, "mail:high")

if tr, ok := inspector.(taskqueue.TaskReader); ok {
    detail, _ := tr.GetTaskInfo(ctx, "mail:high", "task-id")
    _ = detail
}
```

`TaskDetail.Payload` 是已解包后的业务 payload（含 `nil` 与空字节切片的还原）。

### Pending 状态口径与全局分页

在 asynq 中，`TaskStatePending` 统一表示"等待执行"，同时包含普通 `pending` 任务和分组中等待聚合的 `aggregating` 任务：

- `GetQueueStats(ctx, queue).Pending` 返回 `pending + aggregating` 总数，与 `ListTasks(ctx, queue, TaskStatePending, opts).Total` 口径一致。
- `ListTasks` 对 `TaskStatePending` 采用稳定的全局顺序分页：先按入队先后（FIFO）返回普通 `pending` 任务，再按**分组名字典序升序**依次返回各分组内的 `aggregating` 任务（组内按入队秒级时间戳、任务 ID 升序）。
- 分页按窗口有界读取：只拉取覆盖 `[offset, offset+PageSize)` 的分页数据，之前的来源仅通过计数跳过，不会把所有任务全量载入内存；每页返回条数不超过 `PageSize`（默认 30，范围 `[1, 100]`），且不会修改调用方传入的 `ListOptions`。
- 对于 `TaskStatePending`，批量删除覆盖普通任务及分组任务。批量归档沿用原有范围，只处理普通 pending 任务。

### 上下文取消与错误传播

- **预取消不执行写操作**：所有 `Inspector` / `TaskReader` / `TaskController` / `QueueController` 方法在调用底层 asynq 命令前都会检查 `ctx.Err()`。调用前已取消的 `ctx` 会直接返回 `context.Canceled`（或 `context.DeadlineExceeded`），不会修改队列。
- **分阶段检查与不可撤销性**：`ListTasks`（逐分组/分块）、`BatchDeleteTasks(Pending)` 等分阶段操作会在每个可中断阶段前检查 `ctx.Err()`。底层 asynq 批量命令是 Redis 原子脚本，**已经发出的底层命令不承诺撤销**，可能已完成。
- **不忽略部分失败**：
  - `ListTasks` 在枚举分组、查询任一分组（错误信息包含队列与分组名）或读取队列统计总数失败时，返回 `nil` 结果与非 `nil` 错误，不会把部分数据或 `Total=0` 当作完整成功结果返回。
  - `BatchDeleteTasks` / `BatchRunTasks` / `BatchArchiveTasks` 在部分阶段失败或中途取消时，返回**已完成的操作数量**和包装后的错误；调用方可通过 `errors.Is` 判断 `context.Canceled`、`taskqueue.ErrQueueNotFound`、`taskqueue.ErrTaskNotFound` 或底层错误。

## 示例

当前仓库里与最新设计一致的示例：

- `examples/taskqueue-broker-demo/`
- `examples/taskqueue-priority-demo/`

其中：

- broker demo 展示 `ReplySpec` 回调队列的用法
- priority demo 展示队列权重和 `*taskqueue.Task` handler 签名
