# TaskQueue 模块

> 包路径：`github.com/jinleili-zz/nsp-platform/taskqueue`

`taskqueue` 现在是一个纯 broker 抽象层，不再包含 workflow 编排、数据库状态机或 RocketMQ 实现。仓库内当前提供的生产级后端只有 `asynqbroker`。

## 模块定位

- 统一任务消息模型：`Task`
- 统一发布接口：`Broker`
- 统一消费接口：`Consumer`
- 统一巡检接口：`Inspector` 四层体系
- 基于 `trace` 模块透传链路上下文
- 通过 `ReplySpec` 支持 worker 把结果回发到指定队列

不再提供以下能力：

- `Engine`
- `WorkflowDefinition`
- `TaskPayload`
- `TaskResult`
- `CallbackPayload`
- `HandleRaw`
- `rocketmqbroker/`

## 核心类型

```go
type Priority int

const (
    PriorityLow      Priority = 1
    PriorityNormal   Priority = 3
    PriorityHigh     Priority = 6
    PriorityCritical Priority = 9
)

type ReplySpec struct {
    Queue string
}

type Task struct {
    Type     string
    Payload  []byte
    Queue    string
    Reply    *ReplySpec
    Priority Priority
    Metadata map[string]string
    Timeout  time.Duration // Per-task execution timeout; zero means not set
    MaxRetry *int          // Per-task max retry count; nil means not set
}

type TaskInfo struct {
    BrokerTaskID string
    Queue        string
}
```

说明：

- `Payload` 是 broker 不解析的业务数据，通常直接放 JSON。
- `Reply` 为 `nil` 表示 fire-and-forget。
- `Priority` 在当前实现中只是保留字段。
  现在的 asynq 适配并不会自动根据 `Priority` 选队列，业务方应自己决定 `Task.Queue`，消费者再通过 `ConsumerConfig.Queues` 权重体现优先级。
- `Timeout` 零值（或负值）表示未设置，继承 `BrokerConfig.DefaultTimeout`；最终生效的正值会在入队时按秒向上取整（如 `500ms -> 1s`、`1.5s -> 2s`）并输出 warn 日志，再通过 `asynq.Timeout(d)` 限制任务执行时间。超过最大整秒 `time.Duration`（`9223372036s`）时钳制到该上限以避免溢出。
- `MaxRetry` 为 `nil` 表示未设置；非 `nil` 时传递 `asynq.MaxRetry(*n)`，可显式设为 `ptr(0)` 表示不重试（首次出错即归档）。负值会被钳制为 0。
- `BrokerConfig.DefaultTimeout` 和 `BrokerConfig.DefaultMaxRetry` 可设置 Broker 实例级别的默认值。
- 优先级链：`Task 字段 > BrokerConfig 默认 > asynq 内置默认（25 次重试 / 30min 超时）`

## 接口

```go
type Broker interface {
    Publish(ctx context.Context, task *Task) (*TaskInfo, error)
    Close() error
}

type HandlerFunc func(ctx context.Context, task *Task) error

type Consumer interface {
    Handle(taskType string, handler HandlerFunc)
    Start(ctx context.Context) error
    Stop() error
}
```

## Asynq 实现

包路径：`github.com/jinleili-zz/nsp-platform/taskqueue/asynqbroker`

### 发布行为

`asynqbroker.Broker.Publish` 会在以下任一条件满足时，自动把 `Task.Payload` 包装成内部 envelope：

- `ctx` 中存在 `trace.TraceContext`
- `Task.Reply != nil`
- `len(Task.Metadata) > 0`

内部 envelope 字段：

- `_v`: 固定为 `1`
- `_tid`: TraceID
- `_sid`: 发布方 SpanId
- `_smpl`: Sampled
- `_rto`: `ReplySpec` 的 JSON
- `_meta`: `Task.Metadata`
- `payload`: 原始业务 payload 的 base64 字符串；当 `Task.Payload == nil` 时编码为 JSON `null`

如果三者都不存在，通常直接发送原始 payload。

envelope 解包会区分**显式 `null`** 与**字段缺失**：

- `"payload": null` 会被识别为合法 envelope 并还原为 `nil` 业务载荷，同时保留 `_rto`（Reply）、`_meta`（Metadata）与 trace 信息。
- `[]byte{}` 会还原为空字节切片（长度 `0`）。
- 只有同时包含 `_v: 1`、非空 `_smpl` 与 `payload` 键的消息才视为 envelope；缺少任一必需字段、版本不匹配或格式非法的数据均按旧消息/原始业务数据原样返回。
- 空载荷封套还须包含追踪、回复或元数据中的至少一项，且只允许 v1 已知字段。发布时，若原始业务数据本身能被识别为封套，SDK 会额外封装一层。消费端和 Inspector 只解包一次。已入队且与合法封套完全相同的原始消息无法自动区分。

### 消费行为

`asynqbroker.Consumer` 在消费时会：

1. 解包 envelope
2. 恢复 trace 上下文
3. 还原 `ReplySpec`
4. 还原 `Metadata`
5. 构造完整 `*taskqueue.Task` 传给 handler

因此 handler 看到的总是 broker 级模型，而不是 asynq 私有类型；`Consumer` 与 `Inspector` 的 `TaskDetail.Payload` 看到的业务载荷完全一致（包括 `nil` 与空字节切片）。

### 发布端 Redis 建连重试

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

### 超时、重试与限流约定

- **超时精度**：asynq v0.26.0 以整数秒存储超时（`int64(timeout.Seconds())`）。`Broker.Publish` 会对 `Task.Timeout > 0 ? Task.Timeout : BrokerConfig.DefaultTimeout` 的最终正值按秒向上取整（发生取整或钳制时输出 `task timeout rounded up to whole seconds` warn 日志，含 `original` / `effective`），避免亚秒超时截断为 `0` 后退回 30 分钟默认值。两者均为 `0` 时不传 `asynq.Timeout`，保持 asynq 默认 30 分钟。handler 的 `ctx.Deadline()` 从实际开始执行时起算。
- **原生重试与限流预算**：`ConsumerConfig.IsFailure` 与 `RetryDelayFunc` 仅在非 `nil` 时透传给 asynq，适配层不另行投递消息、不改变 asynq 原生重试状态机：
  - `IsFailure` 仅在**剩余重试预算大于零（`Retried < MaxRetry`）**时被调用。返回 `false` 时任务进入 `retry` 但 `Retried` 不递增（限流不消耗预算）；返回 `true` 时 `Retried` 加 `1`。
  - **`MaxRetry=0`（初始预算为零）**：首次返回 error 立即归档（`failed`，`Retried=0`），**不会调用 `IsFailure`**。
  - **最后一次尝试 / 预算刚好耗尽（`Retried >= MaxRetry`）**：asynq 优先按预算耗尽直接归档，**不会调用 `IsFailure`**（例如 `MaxRetry=1` 时，首次普通失败使 `Retried=1`，第二次即使遇到限流也会归档）。
  - 因此 `IsFailure` 返回 `false` 不等于"永不归档"；若业务要求限流绝不进死信，应在业务层单独设计延迟调度与幂等处理。

## 快速开始

### 发布任务

```go
package main

import (
    "context"
    "encoding/json"
    "os"
    "time"

    "github.com/hibiken/asynq"

    "github.com/jinleili-zz/nsp-platform/taskqueue"
    "github.com/jinleili-zz/nsp-platform/taskqueue/asynqbroker"
)

func main() {
    // 发布端自动启用单次 1 秒、整轮 3 秒的拨号策略。
    defaultMaxRetry := 3
    broker := asynqbroker.NewBrokerWithConfig(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR")}, asynqbroker.BrokerConfig{
        DefaultTimeout:  30 * time.Second,
        DefaultMaxRetry: &defaultMaxRetry,
    })
    defer broker.Close()

    body, _ := json.Marshal(map[string]any{
        "order_id": "ORD-001",
        "user_id":  "U-001",
    })

    // Uses broker defaults: 30s timeout, 3 retries
    if _, err := broker.Publish(context.Background(), &taskqueue.Task{
        Type:    "order:create",
        Payload: body,
        Queue:   "orders:high",
        Reply:   &taskqueue.ReplySpec{Queue: "orders:callback"},
        Metadata: map[string]string{
            "tenant": "acme",
        },
    }); err != nil {
        panic(err)
    }

    // Per-task override: 5s timeout, no retry
    noRetry := 0
    if _, err := broker.Publish(context.Background(), &taskqueue.Task{
        Type:     "order:notify",
        Payload:  body,
        Queue:    "orders:high",
        Timeout:  5 * time.Second,
        MaxRetry: &noRetry,
    }); err != nil {
        panic(err)
    }
}
```

### 消费任务

```go
package main

import (
    "context"
    "encoding/json"
    "os"

    "github.com/hibiken/asynq"

    "github.com/jinleili-zz/nsp-platform/taskqueue"
    "github.com/jinleili-zz/nsp-platform/taskqueue/asynqbroker"
)

func main() {
    consumer := asynqbroker.NewConsumer(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR")}, asynqbroker.ConsumerConfig{
        Concurrency: 4,
        Queues: map[string]int{
            "orders:high": 30,
            "orders:low":  10,
        },
    })

    consumer.Handle("order:create", func(ctx context.Context, task *taskqueue.Task) error {
        var payload map[string]any
        if err := json.Unmarshal(task.Payload, &payload); err != nil {
            return err
        }

        // task.Reply / task.Metadata / trace 都已恢复完成
        _ = payload
        return nil
    })

    _ = consumer.Start(context.Background())
}
```

## Inspector

`taskqueue` 保留四层巡检接口体系：

- `Inspector`
- `TaskReader`
- `TaskController`
- `QueueController`

当前 `asynqbroker.Inspector` 实现了全部四层。调用方通过接口断言获取可选能力。

```go
inspector := asynqbroker.NewInspector(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR")})
defer inspector.Close()

queues, _ := inspector.Queues(ctx)
stats, _ := inspector.GetQueueStats(ctx, "orders:high")

if tr, ok := inspector.(taskqueue.TaskReader); ok {
    detail, _ := tr.GetTaskInfo(ctx, "orders:high", "task-id")
    _ = detail
}
```

`TaskDetail.Payload` 返回的是已解包后的业务 payload，不包含内部 trace envelope。

### Pending 统计口径与全局分页

- `TaskStatePending` 统一包含普通 `pending` 任务与分组内等待聚合的 `aggregating` 任务（`TaskDetail.State` 均返回 `TaskStatePending`）。
- `GetQueueStats(ctx, queue).Pending` 统计 `pending + aggregating`，与 `ListTasks(ctx, queue, TaskStatePending, opts).Total` 保持一致。
- `ListTasks` 对 `TaskStatePending` 按稳定全局顺序分页：普通 `pending`（FIFO）在前，随后按**分组名字典序升序**拼接各分组的 `aggregating` 任务（组内按入队秒级时间戳、任务 ID 升序）。
- 查询按窗口有界读取，仅拉取覆盖目标页的分页数据，不会全量载入所有任务；每页条数不超过 `PageSize`（默认 30，最大 100），静态数据集逐页读取无重复、无遗漏，且不修改调用方传入的 `ListOptions`。
- 对于 `TaskStatePending`，批量删除覆盖普通任务及分组任务。批量归档沿用原有范围，只处理普通 pending 任务。

### 取消语义与错误传播

- **预取消**：所有 `Inspector` / `TaskReader` / `TaskController` / `QueueController` 方法在执行底层命令前检查 `ctx.Err()`；调用前已取消的请求直接返回 `context.Canceled` / `context.DeadlineExceeded`，不会修改队列。
- **分阶段检查**：`ListTasks` 在逐分组/分块读取前、`BatchDeleteTasks(Pending)` 在普通 pending 与各分组操作之间均检查 `ctx.Err()`。已发出的底层 asynq Redis 原子命令不承诺撤销，可能已完成。
- **错误与部分完成计数**：
  - `ListTasks` 在分组枚举、任一分组查询（错误含队列与分组名）或队列统计总数读取失败时，返回 `nil` 结果与非 `nil` 错误，不返回"部分数据 + 空错误"或"非空列表 + `Total=0`"。
  - `BatchDeleteTasks` / `BatchRunTasks` / `BatchArchiveTasks` 在失败或中途取消时返回 `(已完成数量, 错误)`，不丢弃已完成计数。
  - 队列不存在错误（含 asynq `GetQueueInfo` 返回的内部 `QueueNotFoundError`）统一映射为 `taskqueue.ErrQueueNotFound`，任务不存在映射为 `taskqueue.ErrTaskNotFound`，均可使用 `errors.Is` 判断。

## 迁移说明

旧接口与新接口的对应关系：

- `HandlerFunc(ctx, *TaskPayload) (*TaskResult, error)` -> `HandlerFunc(ctx, *Task) error`
- `payload.Params` -> `task.Payload`
- `payload.TaskType` -> `task.Type`
- 回调队列字符串/旧 callback 协议 -> `task.Reply`
- `HandleRaw` -> 直接用普通 `Handle` 消费 broker 级消息
- workflow 编排 -> 已移出 `taskqueue`

## 当前约束

- 仓库内只保留 `asynqbroker`
- 不再提供 workflow API
- 不再提供 RocketMQ 实现
- `Priority` 不会自动映射到队列

如果需要新的 broker 后端，应复用 `Task` / `Broker` / `Consumer` / `Inspector` 这些公共接口，而不是重新引入 workflow 语义。
