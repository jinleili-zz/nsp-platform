## Context

当前 `taskqueue/asynqbroker` 包封装了 asynq 客户端，`Broker.Publish` 方法在入队时只传递 `asynq.Queue()` 选项。asynq 的 timeout/retry 是 per-task 属性，在入队时通过 `asynq.Timeout()` 和 `asynq.MaxRetry()` Option 写入 Redis，Consumer 端取任务时读取并执行。

当前 asynq 内置默认值：MaxRetry=25, Timeout=30min。

## Goals / Non-Goals

**Goals:**
- 让发送方可以 per-task 指定 Timeout 和 MaxRetry
- 提供 Broker 实例级别的默认值，减少每次 Publish 时的重复配置
- 保持完全向后兼容，现有代码零修改即可编译
- 覆盖完善的单元测试

**Non-Goals:**
- 不在 Consumer 端添加 timeout/retry 配置（asynq 不支持 Consumer 端覆盖）
- 不实现 per-queue 级别的默认值配置（后续可扩展）
- 不修改 RetryDelayFunc 等高级重试策略（保持 asynq 默认指数退避）
- 不影响 `taskqueue.Broker` 接口签名

## Decisions

### 1. MaxRetry 使用 `*int` 指针类型

**选择**: `MaxRetry *int`

**理由**: 需要区分三种状态：
- `nil` — 未设置，继续查找下一级默认值
- `ptr(0)` — 显式不重试
- `ptr(N)` — 重试 N 次

如果使用 `int`，`0` 既可能表示"未设置"也可能表示"不重试"，语义模糊。

**替代方案**: 使用 `-1` 表示未设置 — 不够 idiomatic，容易出错。

### 2. Timeout 使用 `time.Duration` 零值表示"未设置"

**选择**: `Timeout time.Duration`，零值表示未设置

**理由**: 在我们的优先级链中，Timeout=0 表示"未指定，往下找默认值"。asynq 对 Timeout=0 的处理也是"无超时限制"，但由于我们的逻辑是零值时不传 `asynq.Timeout()` option，asynq 会使用其内置默认（30min），所以不存在歧义。

### 3. 优先级合并放在 Publish 方法中

**选择**: 在 `Broker.Publish` 内实现 `Task 字段 > BrokerConfig 默认 > asynq 内置默认` 合并逻辑

**理由**: 单一职责，合并逻辑集中在一处，便于测试和维护。不需要额外抽取 helper 函数（逻辑简单，只有两层 if 判断）。

### 4. BrokerConfig 新增字段而非新建 struct

**选择**: 直接在现有 `BrokerConfig` 上新增 `DefaultTimeout` 和 `DefaultMaxRetry` 字段

**理由**: `BrokerConfig` 已有 `Logger` 字段，是 Broker 构造时的配置载体。新增字段是 additive 变更，不破坏现有调用方。

## Risks / Trade-offs

- **[语义不一致]** 同一队列中不同 Broker 发出的任务可能有不同 timeout/retry → 这是 by design，发送方拥有决定权，文档需说明
- **[内置默认不可见]** 如果 BrokerConfig 和 Task 都未设置，最终使用 asynq 内置默认，但用户可能不了解这个值 → 在文档中明确说明 asynq 默认值
- **[零值语义]** Timeout=0 在 Task 上表示"未设置"，但 asynq.Timeout(0) 表示"无限制" → 我们的逻辑在零值时不传 option，规避了此歧义
