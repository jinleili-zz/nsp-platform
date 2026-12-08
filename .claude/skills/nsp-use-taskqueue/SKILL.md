---
name: nsp-use-taskqueue
description: 使用 nsp-platform 的 taskqueue 模块（github.com/jinleili-zz/nsp-platform/taskqueue，Asynq 适配在 taskqueue/asynqbroker）。当需要异步任务投递/消费、重试、优先级、Reply 回复模型、任务巡检(Inspector)、或把 trace_id 透传到 worker 时使用。覆盖 Broker.Publish、Task/ReplySpec、Consumer.Handle/Start、HandlerFunc、Priority、Inspector。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 taskqueue 模块

异步任务队列抽象，当前提供基于 Redis 的 Asynq 适配（`taskqueue/asynqbroker`），内置 Reply 回复模型与 trace_id 自动透传。import：`github.com/jinleili-zz/nsp-platform/taskqueue`（适配器 `.../taskqueue/asynqbroker`）。

## 何时用 / 不用

- **用**：异步执行/解耦/重试（发邮件、报表、第三方调用）；与 saga 组合做异步步骤的执行体。
- **不用**：需要跨步骤事务保证（用 `saga`）；同步拿结果（直接 HTTP）。

## 核心 API（以代码为准）

**任务模型**
```go
type Task struct {
    Type     string            // 任务类型标识，如 "create_vrf_on_switch"
    Payload  []byte            // JSON 负载
    Queue    string            // 目标队列
    Reply    *ReplySpec        // 可选：回复路由
    Priority Priority          // 优先级
    Metadata map[string]string // 扩展元数据
    Timeout  time.Duration     // 单任务超时；0=未设置
    MaxRetry *int              // 单任务最大重试；nil=未设置
}
type ReplySpec struct{ Queue string }   // worker 完成后向此队列投回复
type TaskInfo struct{ BrokerTaskID, Queue string }
```

**Priority 常量**：`PriorityLow=1` / `PriorityNormal=3` / `PriorityHigh=6` / `PriorityCritical=9`。

**Broker（生产端）**
- `NewBroker(opt asynq.RedisConnOpt) *Broker` / `NewBrokerWithConfig(opt, BrokerConfig)`
- `Publish(ctx, *Task) (*TaskInfo, error)` / `Close()`

**Consumer（消费端）**
- `NewConsumer(opt, ConsumerConfig) *Consumer`
- `Handle(taskType string, handler HandlerFunc)`：注册某类型任务的处理器
- `Start(ctx) error` / `Stop() error`
- `type HandlerFunc func(ctx context.Context, task *Task) error`（返回 error 仅标记本次失败/触发重试，**不会自动产生回复**）

**Inspector（巡检）**
- `NewInspector(opt)` / `NewInspectorWithConfig(opt, InspectorConfig)`：查队列/任务状态、取消活跃任务（`TaskDetail.Payload` 已自动剥离 trace envelope）。

## 标准接法

**生产端**
```go
broker := asynqbroker.NewBroker(asynq.RedisClientOpt{Addr: ":6379"})
info, err := broker.Publish(ctx, &taskqueue.Task{
    Type:     "ship:create",
    Payload:  payload,
    Queue:    "shipments",
    Priority: taskqueue.PriorityHigh,
    Reply:    &taskqueue.ReplySpec{Queue: "ship:reply"},   // 需要回复时才设
})
```

**消费端**
```go
consumer := asynqbroker.NewConsumer(asynq.RedisClientOpt{Addr: ":6379"}, asynqbroker.ConsumerConfig{ /* Queues, Concurrency 等，见 docs */ })
consumer.Handle("ship:create", func(ctx context.Context, t *taskqueue.Task) error {
    // ctx 里已自动恢复 trace（broker 自动解 envelope），日志/出站自动带 trace_id
    logger.Business().InfoContext(ctx, "handling", logger.FieldTaskID, ...)
    if t.Reply != nil {
        // 回复不会自动产生！必须手动投递
        broker.Publish(ctx, &taskqueue.Task{Type: "ship:reply", Payload: result, Queue: t.Reply.Queue})
    }
    return nil // 非 nil → 标记失败，按重试策略重试
})
consumer.Start(ctx)
```

## 常见坑

- **编排侧等不到 Reply、流程卡住**：① Producer 没设 `task.Reply`，或队列名与编排侧消费的不一致；② Worker 误以为返回 error 就会回复——**回复必须手动 `Publish` 到 `task.Reply.Queue`**。
- **Worker 日志没 trace_id**：上游调用链没注入 trace（检查 `ctx` 来源）；新版本 broker 会自动 wrap/unwrap envelope。
- **重试次数/超时不符预期**：配置链优先级 `Task 字段 > BrokerConfig/ConsumerConfig 默认 > asynq 内置默认`（默认 MaxRetry≈25、Timeout≈30min）。
- **任务积压不消费**：`Consumer.Start()` 没调；`Queues`/权重配错。
- **Inspector 看到的 payload 带乱码 envelope**：旧版本未自动剥离，升级到最新版（`TaskDetail.Payload` 已去 wrapper）。

## 深入

权威文档 `docs/taskqueue.md`、`docs/modules/taskqueue.md`、`docs/taskqueue_inspector.md`、`taskqueue/GUIDE.md`；可运行示例 `examples/taskqueue-reply-demo/`、`examples/taskqueue-ratelimit-demo/`。与 saga 组合见 `nsp-use-saga`；trace 透传见 `nsp-use-trace`；选型见 `nsp-platform`；排障见 `nsp-diagnose`。
