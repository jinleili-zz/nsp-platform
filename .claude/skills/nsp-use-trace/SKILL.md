---
name: nsp-use-trace
description: 使用 nsp-platform 的 trace 模块（github.com/jinleili-zz/nsp-platform/trace）。当需要跨服务 trace_id/span_id 透传、Gin 入口注入 trace、出站 HTTP 自动带 trace、或把 trace_id 透传到 taskqueue worker 时使用。覆盖 TraceMiddleware、TracedClient、TraceContext、B3 Header、GetInstanceId。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 trace 模块

自研轻量分布式追踪，基于 B3 Multi Header 协议（非 OpenTelemetry），自动与 logger 的 trace_id 关联。import：`github.com/jinleili-zz/nsp-platform/trace`。

## 何时用 / 不用

- **用**：nsp 服务间的链路追踪；让日志统一带 trace_id；把 trace 透传到 taskqueue worker。
- **不用**：需要接入 Jaeger/Zipkin/OTel 生态、需要采样策略可视化、需要 metrics 关联——本模块只做 ID 透传与日志关联，不提供后端收集。

## 核心 API（以代码为准）

**ID 与上下文**
- `GetInstanceId() string`：读取实例 ID（K8s 中即 Pod 名，源自 `HOSTNAME`）。
- `NewTraceID() string` / `NewSpanId() string`：生成 ID（TraceID 兼容 64bit/128bit，16 或 32 位 hex）。
- `TraceContext{ TraceID, SpanId, ParentSpanId }`（root span 的 `ParentSpanId` 为空）；`tc.IsRoot() bool`。

**入口提取 / 注入**
- `Extract(r *http.Request, instanceId string) *TraceContext`：从入站请求继承上游 trace（无则新建）。
- `Inject(req *http.Request, tc *TraceContext)`：把 trace 写入出站请求 Header。
- `InjectResponse(w http.ResponseWriter, tc)`：写响应头（`X-B3-TraceId`/`X-Request-Id`）。

**Context**
- `ContextWithTrace(ctx, tc)`、`TraceFromContext(ctx) (*TraceContext, bool)`、`MustTraceFromContext(ctx) *TraceContext`。

**Gin 中间件**
- `TraceMiddleware(instanceId string) gin.HandlerFunc`：注入 trace 到 ctx + logger context + 响应头。
- `TraceFromGin(c *gin.Context) (*TraceContext, bool)`。

**出站 HTTP 客户端**
```go
var httpClient = trace.NewTracedClient(nil)   // 包一层，自动 Inject
resp, err := httpClient.Post(ctx, url, "application/json", body)
// 方法：Do(req) / Get(ctx,url) / Post(ctx,url,contentType,body) / Client() *http.Client
```

**Header 常量**：`HeaderTraceID`、`HeaderSpanId`、`HeaderSampled`、`HeaderRequestID`。

**metadata 互转（用于 taskqueue 透传）**
- `MetadataFromContext(ctx) map[string]string`、`MetadataFromTraceContext(tc) map[string]string`、`TraceFromMetadata(metadata, instanceId) *TraceContext`。

## 标准接法

**1. 入口（Gin）**：注册 `TraceMiddleware`（在访问日志与 auth 之前）。
```go
instanceId := trace.GetInstanceId()
r.Use(trace.TraceMiddleware(instanceId))
```

**2. 服务间出站调用**：用 `TracedClient`，`ctx` 一路传下去即自动透传：
```go
resp, err := httpClient.Post(ctx, "http://stock/deduct", "application/json", body)
```

**3. 透传到 taskqueue worker**：`broker.Publish(ctx, task)` 自动把 trace 包进 envelope；worker 侧 `Consumer` 自动解包，handler 的 `ctx` 里已恢复 `TraceContext`，因此 worker 内 `logger.InfoContext(ctx,...)` 与出站 `TracedClient` 都自动带 trace_id（无需手动处理）。详见 `nsp-use-taskqueue`。

## 常见坑

- **下游日志没 trace_id**：出站没用 `TracedClient`，而是裸 `http.Client`；或 `ctx` 没从上层透传。
- **入口 trace 缺失**：`TraceMiddleware` 注册顺序靠后（必须在 LogAccess、Auth 之前）。
- **多级 span**：每次 `Extract` 会生成新 `SpanId` 并把上游的作为 `ParentSpanId`（平台不透传 `ParentSpanId` Header，仅 `TraceID/SpanId`）。

## 深入

权威文档 `docs/modules/trace.md`；可运行示例 `examples/server/`（含中间件链 + 出站调用）。选型见 `nsp-platform` skill；排障见 `nsp-diagnose`。
