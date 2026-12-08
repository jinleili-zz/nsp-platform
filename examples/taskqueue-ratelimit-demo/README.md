# Taskqueue Rate-Limit Demo

演示如何基于 `taskqueue` / `asynqbroker` 实现消息队列的**任务处理限流**，对应 [asynq 官方 Rate Limiting wiki](https://github.com/hibiken/asynq/wiki/Rate-Limiting)。

## 它验证什么

asynq 限流方案依赖两个 `asynq.Config` 字段，本仓库通过 `asynqbroker.ConsumerConfig` 暴露出来：

- **`IsFailure func(error) bool`** —— 判断 handler 返回的 error 是否算"失败"。返回 `false` 时任务仍会重试，但 `retried` 计数**不递增**，因此不会因重试次数耗尽被归档（进死信）。限流是"暂时拒绝"，本不该算失败、不该被丢弃。
- **`RetryDelayFunc`** —— 决定重试延迟。结合自定义 `RateLimitError`，可按 `RetryIn` 精确调度重试，而非默认指数退避。

本 demo 通过 **`NO_ISFAILURE` 环境变量切换对照组**，直观对比这两个配置的作用：

| 运行方式 | consumer 配置 | 预期结果 |
|---|---|---|
| `go run ./cmd/consumer`（默认） | `IsFailure = !IsRateLimitError(err)` | 任务在下游恢复后**全部 completed**，`retried=0`，**0 归档** |
| `NO_ISFAILURE=1 go run ./cmd/consumer` | 不配 `IsFailure`（默认：所有 error 都算失败） | 任务在 warmup 窗口内 `retried` 增长至 `MaxRetry`，**绝大多数被归档丢弃** |

> 两组使用**相同**的 `RetryDelayFunc`、**相同**的 `MaxRetry=10`、**相同**的入队任务，唯一变量是 `IsFailure`。

## 场景设计

```
Producer ──[ratelimit:jobs]──> Consumer (handler)
                                  │
                                  ├─ 下游 warmup 窗口（启动后 8s）：直接返回 RateLimitError{RetryIn: 500ms}
                                  └─ 窗口结束：令牌桶限流 rate=2/s burst=3，取不到令牌返回 RateLimitError
```

- consumer 模拟下游服务"启动后 8 秒不可用"，之后以 `2 events/s` 限流（`golang.org/x/time/rate`）。
- 一次性入队 12 个任务；warmup 窗口内它们全部被限流，按 `500ms` 重试。
- producer 固定 `MaxRetry=10` 入队，轮询 `Inspector` 统计直到所有任务进入终态（completed 或 archived）。

## 快速开始

### 1. 启动 Redis

```bash
docker-compose up -d
# 或使用已有 Redis：
export REDIS_ADDR=127.0.0.1:6379
```

### 2. 正确组：先启动 consumer（终端 A）

```bash
cd examples/taskqueue-ratelimit-demo
go run ./cmd/consumer
```

### 3. 入队（终端 B）

```bash
go run ./cmd/producer
```

预期输出：

```
=== Rate Limit Demo Result ===
  completed=12  archived(failed)=0  retry=0  pending=0  scheduled=0
--- Completed (expect retried=0 when IsFailure configured): 12 ---
  seq=1  retried=0/10  completed_at_offset=0s
  seq=2  retried=0/10  completed_at_offset=500ms
  ...
=== Conclusion ===
  全部 12 个任务最终 completed、0 归档。
  → IsFailure 生效：限流 error 未被计入失败，任务在窗口结束后被正常处理。
```

### 4. 对照组：停掉 consumer，加 `NO_ISFAILURE=1` 重新启动

```bash
# 终端 A（Ctrl-C 停掉旧 consumer 后）
NO_ISFAILURE=1 go run ./cmd/consumer
# 终端 B
go run ./cmd/producer
```

预期输出：`archived(failed)` 占绝大多数，`completed≈0`，archived 任务 `retried=10/10`。

### 5. 清理

```bash
docker-compose down
```

## 关键代码位置

- 限流 error 与重试延迟：`types.go` —— `RateLimitError` / `IsRateLimitError` / `RetryDelay`
- consumer 限流配置与切换：`cmd/consumer/main.go` —— `IsFailure` / `RetryDelayFunc` / 下游 warmup 窗口
- producer 入队与统计：`cmd/producer/main.go` —— `MaxRetry` / `Inspector` 轮询

## 与 wiki 的对应关系

本 demo 在 wiki 示例基础上做了两处适配：

1. 通过 `asynqbroker.ConsumerConfig.IsFailure` / `RetryDelayFunc` 配置（而非直接操作 `asynq.Config`），保持 taskqueue 抽象层一致。
2. handler 签名是 `func(ctx, *taskqueue.Task) error`（broker 级 Task），`task.Payload` 已是业务原文，无需手动解 envelope。
