## Why

当前 taskqueue 的 asynq 实现没有暴露任务超时（Timeout）和重试次数（MaxRetry）的配置，所有任务都使用 asynq 内置默认值（25 次重试 / 30min 超时）。业务方需要根据任务类型控制超时和重试策略，例如快速通知任务需要短超时少重试，而重计算任务需要长超时多重试。

## What Changes

- 在 `taskqueue.Task` struct 上新增 `Timeout time.Duration` 和 `MaxRetry *int` 字段，让发送方可以 per-task 指定策略
- 在 `asynqbroker.BrokerConfig` 上新增 `DefaultTimeout time.Duration` 和 `DefaultMaxRetry *int` 字段，作为 Broker 实例级别的默认值
- 修改 `asynqbroker.Broker.Publish` 实现优先级合并逻辑：Task 字段 > BrokerConfig 默认 > asynq 内置默认
- 新增单元测试覆盖各种配置组合场景
- 更新 example 示例代码演示新字段用法

## Capabilities

### New Capabilities
- `task-timeout-retry`: 为 taskqueue 的 Broker 端提供任务超时时间和重试次数的可配置能力，支持 per-task 和 per-broker 默认两个层级

### Modified Capabilities

## Impact

- `taskqueue/task.go` — Task struct 新增字段（additive，不破坏现有调用方）
- `taskqueue/asynqbroker/logging.go` — BrokerConfig struct 新增字段（additive）
- `taskqueue/asynqbroker/broker.go` — Publish 方法增加 Option 组装逻辑
- `taskqueue/asynqbroker/broker_consumer_test.go` — 新增测试用例
- `examples/taskqueue-reply-demo/cmd/producer/main.go` — 示例演示新字段
- 无破坏性变更，所有现有代码无需修改即可正常编译运行
