---
name: nsp-platform
description: nsp-platform 基础平台的选型与组合入口。当业务方在 Go 微服务中需要分布式事务、异步任务、分布式锁、链路追踪、AKSK 签名认证、结构化日志或配置管理时，或在搭建新服务、不确定该用哪个模块、如何编排中间件链时使用。先看本 skill 做选型，再进入对应的 nsp-use-<module> 子 skill。模块 import 路径为 github.com/jinleili-zz/nsp-platform/<module>（根包，无 pkg/）。
metadata:
  author: nsp-platform
  version: "1.0"
---

# nsp-platform 选型与组合入口

nsp-platform 是一组可独立组合的 Go 基础能力库。本 skill 只负责**选型 + 组合 + 标准接法**；单个模块的完整 API 与细节请进入对应的 `nsp-use-<module>` 子 skill 或 `docs/modules/<module>.md`。

> **关键提醒**：所有模块的 import 路径是根包 `github.com/jinleili-zz/nsp-platform/<module>`，**不是** `pkg/<module>`。仓库历史资料（含 `docs/prompts/`）中残留的旧路径与旧 API 名（如 `KeyXxx`/`Mutex`/`Factory`）均已过时，以代码为准。

## 一、七个模块速查

| 模块 | import 路径 | 用它当…… | 别用它当…… |
|------|------------|---------|-----------|
| **logger** | `.../nsp-platform/logger` | 结构化日志、访问日志、三分类（access/platform/business） | 纯文本 print 调试 |
| **trace** | `.../nsp-platform/trace` | 跨服务 trace_id/span_id 透传（B3 协议）、关联日志 | 接入 OpenTelemetry/Jaeger 的场景（本平台自研轻量方案） |
| **auth** | `.../nsp-platform/auth` | 服务间 AK/SK HMAC-SHA256 签名认证、防重放 | 面向终端用户的登录/JWT/OAuth |
| **config** | `.../nsp-platform/config` | 配置加载、热更新、环境变量覆盖 | 需要配置中心（Apollo/Nacos）集中下发 |
| **lock** | `.../nsp-platform/lock` | 多实例间对**单个资源**的互斥（Redis 后端） | 跨服务的最终一致性（用 saga） |
| **saga** | `.../nsp-platform/saga` | 跨多服务的长事务编排、自动补偿回滚（PostgreSQL 后端） | 单资源原子操作（用 lock）；无补偿语义的流程 |
| **taskqueue** | `.../nsp-platform/taskqueue` | 异步任务投递/消费/重试/巡检（Asynq/Redis 后端） | 需要事务性保证（用 saga）；同步拿结果 |

## 二、选型决策（最常混淆的三个）

**「我要保证一致性 / 互斥 / 异步」——先按这条决策：**

```
需求是「跨多个服务，最终一致」？
 ├─ 是，且每步都有补偿语义、要自动回滚   → saga
 └─ 否
需求是「同一资源多实例互斥」？
 ├─ 是，单资源原子保护                   → lock
 └─ 否
需求是「异步执行 / 解耦 / 重试」？
 ├─ 是，不需要事务保证                   → taskqueue
 └─ 否                                   → 普通同步调用即可
```

**saga vs taskqueue（跨服务一致性最易混）：**
- **saga**：步骤有严格顺序依赖、每步可补偿、失败要自动回滚已完成的步骤。
- **taskqueue**：任务可独立异步执行、靠重试而非补偿、不需要跨步骤事务。
- **两者组合**（常见）：saga 的某个 async 步骤里投递 taskqueue 任务，worker 完成后**手动**向 `ReplySpec.Queue` 投回复，saga 轮询该回复推进。详见 `nsp-use-saga` + `nsp-use-taskqueue`。

## 三、搭建新服务：标准中间件链

任何对外提供 HTTP 服务的 nsp 服务，推荐**固定**这条中间件顺序（顺序错会导致 trace_id 丢失、认证错位）：

```go
r := gin.New()
r.Use(gin.Recovery())                          // 1. 兜底 panic
r.Use(trace.TraceMiddleware(instanceId))        // 2. 注入 trace_id/span_id 到 ctx + 响应头
r.Use(accessLogMiddleware())                    // 3. 访问日志（依赖上一步注入的 trace）
r.Use(auth.AKSKAuthMiddleware(verifier, opt))   // 4. AK/SK 签名校验
```

ctx 在链中的流转：`TraceMiddleware` 写入 `TraceContext` + trace_id → `accessLog` 读 trace_id 调 `logger.LogAccess` → `AKSKAuthMiddleware` 写入 `*Credential`。Handler 里即可：

```go
ctx := c.Request.Context()
tc, _ := trace.TraceFromGin(c)          // 或 trace.TraceFromContext(ctx)
cred, _ := auth.CredentialFromGin(c)    // 或 auth.CredentialFromContext(ctx)
logger.Business().InfoContext(ctx, "done", "operator", cred.Label)
```

**完整可运行骨架见** `examples/server/`（含 init/logger/trace/auth 全链路）。

## 四、跨模块组合的三个标准模式

1. **HTTP 服务全链路**：`Recovery → TraceMiddleware → LogAccess → AKSKAuthMiddleware → Handler → TracedClient 出站`。出站调用用 `trace.NewTracedClient(nil)` 自动透传 trace；service 层用 `auth.CredentialFromContext(ctx)` 取凭证。→ 见本 skill第三节 + `nsp-use-trace`、`nsp-use-auth`。

2. **saga 编排 + taskqueue 异步执行 + Reply 回调**：saga 定义 `StepTypeAsync` 步骤（含 `PollURL/PollSuccessPath/PollSuccessValue`），worker 在 handler 里处理后，向 `task.Reply.Queue` 投回复任务，saga poller 轮询推进。→ 见 `nsp-use-saga`、`nsp-use-taskqueue`，demo 见 `examples/taskqueue-reply-demo/`。

3. **trace_id 透传到 taskqueue worker**：`broker.Publish(ctx, task)` 自动把 trace_id 包进 envelope；worker 侧 `Consumer` 自动解包、在 handler 的 ctx 里恢复 `TraceContext`，因此 worker 内的 `logger.InfoContext(ctx,...)` 与出站 `TracedClient` 都自动带 trace_id。→ 见 `nsp-use-trace`、`nsp-use-taskqueue`。

## 五、下一步：进入子 skill 或文档

选定模块后，进入对应的子 skill 获取准确 API、标准接法、常见坑：

- 日志/访问日志 → `nsp-use-logger`
- 链路追踪 → `nsp-use-trace`
- AK/SK 认证 → `nsp-use-auth`
- 配置加载/热更新 → `nsp-use-config`
- 分布式锁 → `nsp-use-lock`
- SAGA 事务 → `nsp-use-saga`
- 异步任务队列 → `nsp-use-taskqueue`
- 线上排障（trace_id 丢失、401、pending 卡住等） → `nsp-diagnose`

权威文档：`docs/overview.md`（总览/中间件链/FAQ）、`docs/modules/<module>.md`（各模块完整 API）。可运行参考：`examples/`（server、saga-demo、lock-demo、taskqueue-reply-demo 等）。
