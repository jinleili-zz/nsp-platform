---
name: nsp-diagnose
description: nsp-platform 线上/开发期故障诊断。当业务方报告 trace_id 丢失、日志没 trace、AK/SK 401/认证失败、Nonce 重放、分布式锁阻塞不返回/获取失败、saga 事务一直 pending 不推进、SubmitAndWait 报错、taskqueue 等不到 Reply/流程卡住、任务积压不消费、config 热更新不生效、日志丢失或膨胀等问题时使用，按「症状 → 根因 → 修复」定位。先看症状速查表锁定模块，再看对应 nsp-use-<module> 细节。
metadata:
  author: nsp-platform
  version: "1.0"
---

# nsp-platform 故障诊断

按「症状 → 模块 → 根因 → 修复」定位。先用【症状速查表】锁定模块，再查对应章节，必要时进入 `nsp-use-<module>` skill 看完整 API。

## 症状速查表

| 症状关键词 | 模块 | 最常见根因 |
|------|------|-----------|
| 日志里没有 trace_id | trace / logger | TraceMiddleware 顺序错 / 没用 XxxContext |
| AK/SK 401，签名看着对 | auth | 时钟差>5min / Nonce 重用 / Header 大小写 / body 被改 |
| 多实例防重放失效 | auth | 用了 MemoryNonceStore（不跨进程） |
| `Acquire` 阻塞不返回 | lock | ctx 没设 Deadline / Redis 连不上 |
| 锁丢了或 Release 报 expired | lock | TTL 过短没开 Watchdog |
| saga 一直 `pending` | saga | 没调 engine.Start / 没建表 / PG 连接 |
| 异步步一直 `polling` | saga | PollSuccessPath/Value 与响应字段不匹配 |
| `SubmitAndWait` 报 Disappeared | saga | 等待期事务被删 / 存储异常 |
| 等不到 Reply、流程卡住 | taskqueue | 没设 task.Reply / worker 没手动投回复 |
| worker 日志没 trace_id | taskqueue/trace | 上游 ctx 无 trace / broker 版本旧 |
| 任务积压不消费 | taskqueue | 没调 Consumer.Start / 队列权重错 |
| 热更新不生效 | config | Watch=false / 没先 Load / fsnotify 不支持 |

## trace / logger

- **日志无 trace_id**：① 确认 `trace.TraceMiddleware` 注册在访问日志中间件**之前**；② 确认日志用的是 `logger.InfoContext(ctx,...)` 等 Context 版，而非 `logger.Info(...)`；③ 出站调用用的是 `trace.NewTracedClient`，且 `ctx` 从上层一路透传。
- **下游服务日志无 trace_id**：出站用了裸 `http.Client` 而非 `TracedClient`。

## auth

- **401 签名看着对**：① 客户端/服务端时钟差 > `DefaultTimestampTolerance`(5min)，查 NTP；② 同一 Nonce 15 分钟内复用；③ `X-NSP-SignedHeaders` 中 Header 名必须**小写**；④ body 签名后被框架改写。
- **多实例防重放失效**：`MemoryNonceStore` 不跨进程——切 Redis 版（`SETNX`+TTL）。
- **AK 存在却 401**：`Credential.Enabled=false`。
- **签名比较侧信道**：自定义校验必须用 `hmac.Equal`，勿用 `==`。

## lock

- **`Acquire` 阻塞**：默认重试 32 次（约 3.2–4.8s），给 `ctx` 设 `WithTimeout`；检查 Redis 连接；检查是否有节点崩溃持锁未释放（等 TTL）。
- **`Release`/`Renew` 报 `ErrLockExpired`**：业务超 TTL 锁已过期——开 `WithWatchdog()` 自动续期，或调大 TTL。
- **崩溃后锁不释放**：靠 TTL 过期；TTL 别设过长。

## saga

- **一直 `pending`**：① 没调 `engine.Start(ctx)`；② PG 连接异常；③ 没建表（`psql -f saga/migrations/saga.sql`，含 `saga_transactions`/`saga_steps`/`saga_poll_tasks`）。
- **异步步一直 `polling`**：核对 `PollSuccessPath`/`PollSuccessValue`/`PollFailureValue` 与下游响应字段；下游响应必须是含 `code` 的 JSON。
- **补偿失败卡住**：补偿必须幂等可重入；查 `MaxRetry`。
- **多副本重复执行同一事务**：用 `SubmitOnce(externalKey)` + CAS 状态更新（见 `docs/saga_multiple_instance.md`）。
- **`SubmitAndWait` 返回 `ErrTransactionDisappeared`**：等待期事务被删/存储异常，查存储。
- **action 请求未带鉴权**：配置 `AuthAK`；为空则不签名。

## taskqueue

- **等不到 Reply**：① Producer 设了 `task.Reply=&ReplySpec{Queue:...}` 且队列名与编排侧一致；② Worker handler 内**手动** `Publish` 回 `task.Reply.Queue`（返回 error 不产生回复）；③ Broker 连接正常、消息未积压。
- **worker 无 trace_id**：上游 ctx 已注入 trace；新版本 broker 自动 wrap/unwrap envelope。
- **重试/超时不符**：优先级 `Task 字段 > Broker/ConsumerConfig > asynq 默认`(MaxRetry≈25/Timeout≈30min)。
- **积压不消费**：`Consumer.Start(ctx)` 已调；`Queues` 与权重正确。
- **Inspector 看到 payload 带 envelope**：升级到最新版（`TaskDetail.Payload` 自动去 wrapper）。

## config

- **热更新不生效**：① `Option.Watch=true`；② 成功调过一次 `Load`（watcher 在此之后启动）；③ 文件系统支持 `fsnotify`（NFS/某些挂载不支持 inotify）；④ 改完等 50ms 去抖。
- **环境变量不生效**：格式 `NSP_SERVER_PORT`（`EnvPrefix=NSP` + 路径大写 + 下划线）。
- **未知字段报错**：严格模式 `UnmarshalExact`——核对 `mapstructure` tag。
- **进程被回调 panic 拖垮 / goroutine 泄漏**：回调内 `defer/recover`；`defer loader.Close()`。

## 深入

各模块完整 API 与接法见对应 `nsp-use-<module>` skill；总览与中间件链见 `nsp-platform` skill、`docs/overview.md`。
