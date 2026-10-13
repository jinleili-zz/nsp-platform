---
name: nsp-use-logger
description: 使用 nsp-platform 的 logger 模块（github.com/jinleili-zz/nsp-platform/logger）。当需要结构化日志、访问日志、日志三分类（access/platform/business）、日志轮转/采样、或要让日志自动带上 trace_id/span_id 时使用。覆盖 Init 初始化、Access/Business 分类、LogAccess 访问日志、Context 关联 trace。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 logger 模块

基于 zap + slog 桥接的统一结构化日志，内置 trace_id 关联与三分类体系。import：`github.com/jinleili-zz/nsp-platform/logger`。

## 何时用 / 不用

- **用**：所有 nsp 服务的结构化日志；HTTP 访问日志；按 access/platform/business 分类落盘。
- **不用**：临时调试 print（用 `DevelopmentConfig`）；需要日志聚合中心 agent 侧采集格式定制（自行适配输出）。

## 核心 API（以代码为准）

**初始化与生命周期**
```go
logger.Init(logger.DefaultConfig("my-service"))     // 生产：JSON + 轮转
// logger.Init(logger.DevelopmentConfig("my-service")) // 开发：console + 彩色
defer logger.Sync()                                  // 退出前必须 flush
```
- `DefaultConfig(name)` / `DevelopmentConfig(name)` / `DefaultMultiCategoryConfig(name)`（三分类落盘）/ `FileMultiCategoryConfig(name, dir)`
- `DefaultRotationConfig()`、`DefaultAccessLogConfig()`

**三分类日志器**（`LogCategory`：`CategoryAccess` / `CategoryPlatform` / `CategoryBusiness`）
```go
logger.Access().InfoContext(ctx, ...)    // 访问日志
logger.Platform().Info(...)              // 平台/框架日志
logger.Business().InfoContext(ctx, ...)  // 业务日志
logger.Biz()                             // = Business() 的短名
logger.ForCategory(logger.CategoryAccess)
```

**全局函数**（等价于默认 logger）
`Debug/Info/Warn/Error/Fatal(msg, args...)`、`Debugf/Infof/...`、以及 **Context 版** `DebugContext/InfoContext/WarnContext/ErrorContext(ctx, msg, args...)`、`...Contextf`。`args` 为 slog 风格 key-value 对。

**Context 关联（trace_id 自动注入的关键）**
- `logger.ContextWithTraceID(ctx, id)` / `logger.ContextWithSpanID(ctx, id)` / `logger.ContextWithLogger(ctx, l)`
- `logger.FromContext(ctx) Logger`
- **只有用 `XxxContext(ctx, ...)` 形式才会自动带 trace_id/span_id**；裸 `logger.Info(...)` 不会。

**标准字段常量**（统一 key，命名一律 `FieldXxx`，非 `KeyXxx`）
`FieldService`、`FieldTraceID`、`FieldSpanID`、`FieldUserID`、`FieldRequestID`、`FieldModule`、`FieldMethod`、`FieldPath`、`FieldHTTPMethod`、`FieldHTTPPath`、`FieldHTTPStatus`、`FieldLatencyMS`、`FieldHTTPLatency`、`FieldClientIP`、`FieldError`、`FieldPeerAddr`、`FieldQueue`、`FieldTaskID`、`FieldTaskType`、`FieldRetryCount`、`FieldWorkerID` 等。

**访问日志**
```go
logger.LogAccess(ctx, &logger.AccessLogEntry{
    Method: c.Request.Method, Path: c.Request.URL.Path, Query: c.Request.URL.RawQuery,
    ClientIP: c.ClientIP(), UserAgent: c.Request.UserAgent(), Referer: c.Request.Referer(),
    Status: c.Writer.Status(), BodySize: c.Writer.Size(),
})
```
`AccessLogEntry` 字段：`Method/Path/Query/ClientIP/UserAgent/Referer/RequestID/Status/BodySize`（外加 LatencyMS 等按需补充）。

## 标准接法：访问日志中间件

平台未内置 Gin 访问日志中间件，需基于 `LogAccess` 自行组装，**且必须注册在 `TraceMiddleware` 之后**（否则拿不到 trace_id）：

```go
func accessLogMiddleware() gin.HandlerFunc {
    return func(c *gin.Context) {
        start := time.Now()
        c.Next()
        entry := &logger.AccessLogEntry{
            Method: c.Request.Method, Path: c.Request.URL.Path,
            ClientIP: c.ClientIP(), Status: c.Writer.Status(),
            LatencyMS: time.Since(start).Milliseconds(),
        }
        if tc, ok := trace.TraceFromGin(c); ok {
            entry.TraceID = tc.TraceID   // 注：AccessLogEntry 含 TraceID/SpanID 字段
            entry.SpanID = tc.SpanId
        }
        logger.LogAccess(c.Request.Context(), entry)
    }
}
```

## 常见坑

- **日志里没有 trace_id**：① `TraceMiddleware` 是否在访问日志中间件之前；② 是否用了 `XxxContext(ctx,...)` 而非 `Info(...)`。
- **程序退出丢日志**：漏了 `defer logger.Sync()`。
- **高 QPS 日志拖慢**：未启用 `SamplingConfig`（`Initial`/`Thereafter`）。
- **文件膨胀**：未配 `RotationConfig`（`MaxSize`/`MaxBackups`/`MaxAge`）。

## 深入

权威文档 `docs/modules/logger.md`；可运行示例 `examples/logger-example/`、`examples/logger-file-example/`。选型与中间件链见 `nsp-platform` skill。
