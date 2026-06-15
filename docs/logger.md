# Logger 模块

> 包路径：`github.com/jinleili-zz/nsp-platform/logger`

## 功能说明

Logger 模块解决以下问题：

- **统一日志格式**：所有微服务使用一致的 JSON 结构化日志格式
- **分类日志输出**：Access / Platform / Business 三类日志可独立配置
- **链路追踪集成**：自动从 Context 提取 trace_id、span_id
- **动态级别调整**：运行时切换日志级别，无需重启服务
- **高性能输出**：基于 Zap 实现，支持采样和异步写入

---

## 核心接口

```go
// Logger 主日志接口
type Logger interface {
    // 基础日志方法（支持 key-value 或 slog.Attr）
    Debug(msg string, args ...any)
    Info(msg string, args ...any)
    Warn(msg string, args ...any)
    Error(msg string, args ...any)
    Fatal(msg string, args ...any)  // 记录后调用 os.Exit(1)

    // Context 感知日志方法（自动提取 trace_id/span_id）
    DebugContext(ctx context.Context, msg string, args ...any)
    InfoContext(ctx context.Context, msg string, args ...any)
    WarnContext(ctx context.Context, msg string, args ...any)
    ErrorContext(ctx context.Context, msg string, args ...any)

    // 派生 Logger
    With(args ...any) Logger           // 附加固定字段
    WithGroup(name string) Logger      // 字段分组
    WithContext(ctx context.Context) Logger  // 从 Context 提取字段
    Sugar() SugaredLogger              // 获取 printf 风格视图（见 SugaredLogger）

    // 管理方法
    Sync() error                       // 刷新缓冲区
    SetLevel(level string) error       // 动态设置级别
    GetLevel() string                  // 获取当前级别
    Handler() slog.Handler             // 获取底层 Handler
}
```

> **注意：分类日志（Access / Platform / Business）不是 `Logger` 接口的方法**，而是包级函数：`logger.Access()`、`logger.Platform()`、`logger.Business()`（另见 `logger.Biz()`、`logger.ForCategory()`）。需要 `InitMultiCategory` 初始化后才生效；未初始化时它们退化为返回全局 Logger。详见下文「多类别日志模式」。

---

## 配置项

### 基础配置 `Config`

| 字段名 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `Level` | `Level` | `"info"` | 日志级别：debug/info/warn/error |
| `Format` | `Format` | `"json"` | 输出格式：json/console |
| `ServiceName` | `string` | **必填** | 服务名称，每条日志都会携带 |
| `OutputPaths` | `[]string` | `["stdout"]` | 输出目标：stdout/stderr/文件路径 |
| `Outputs` | `[]OutputConfig` | `nil` | 高级多输出配置（与 OutputPaths 互斥） |
| `Rotation` | `*RotationConfig` | `nil` | 日志轮转配置（仅在输出到文件时生效；`DefaultConfig`/`MultiOutputConfig` 等预设会预填） |
| `EnableCaller` | `bool` | `false` | 是否记录调用位置（结构体零值为 `false`；`DefaultConfig` 等预设构造器设为 `true`） |
| `EnableStackTrace` | `bool` | `false` | Error 级别是否记录堆栈（结构体零值为 `false`；`DefaultConfig` 等预设构造器设为 `true`） |
| `Development` | `bool` | `false` | 开发模式（彩色输出、详细堆栈） |
| `Sampling` | `*SamplingConfig` | 见下表 | 采样配置（高吞吐场景） |

### 日志轮转配置 `RotationConfig`

| 字段名 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `MaxSize` | `int` | `100` | 单文件最大 MB 数 |
| `MaxBackups` | `int` | `7` | 保留的历史文件数 |
| `MaxAge` | `int` | `30` | 历史文件保留天数 |
| `Compress` | `bool` | `true` | 是否 gzip 压缩历史文件 |
| `LocalTime` | `bool` | `true` | 文件名使用本地时间 |

### 采样配置 `SamplingConfig`

| 字段名 | 类型 | 默认值 | 说明 |
|--------|------|--------|------|
| `Initial` | `int` | `100` | 每秒完整输出的日志条数 |
| `Thereafter` | `int` | `10` | 超出后每 N 条输出一条 |

> **说明**：`Config.applyDefaults()` 仅在字段为零值时补 `Level`（`info`）、`Format`（`json`）、`OutputPaths`（`["stdout"]`），**不会**补 `EnableCaller` / `EnableStackTrace` / `Rotation`。直接 `&Config{ServiceName: "xxx"}` 构造时这三项均为零值/nil；若需开启，请使用下表的预设构造器或显式赋值。

### 预设构造器

推荐用预设构造器，避免逐字段手填：

| 函数 | 适用场景 | 关键差异 |
|------|----------|----------|
| `DefaultConfig(name)` | 生产环境（单输出） | JSON / info / 开启 sampling 与轮转 / EnableCaller+StackTrace=true |
| `DevelopmentConfig(name)` | 本地开发 | console / debug / **关闭** sampling 与轮转 / Development=true |
| `MultiOutputConfig(name, file)` | 同时输出到控制台与文件 | stdout(console) + file(json+轮转) |
| `ResolveConfig(name, mode)` | 按环境变量切换 | `mode` 为 `"prod"`/`"production"` 用 `DefaultConfig`，其余用 `DevelopmentConfig` |

```go
// 根据 LOG_MODE 环境变量选择预设
cfg := logger.ResolveConfig("order-service", os.Getenv("LOG_MODE"))
if err := logger.Init(cfg); err != nil {
    panic(err)
}
```

---

## 快速使用

### 单一 Logger 模式

```go
package main

import (
    "context"

    "github.com/jinleili-zz/nsp-platform/logger"
)

func main() {
    // 生产环境配置
    cfg := logger.DefaultConfig("order-service")
    if err := logger.Init(cfg); err != nil {
        panic(err)
    }
    defer logger.Sync()

    // 基础日志
    logger.Info("服务启动", "port", 8080)

    // 带字段的日志
    orderLogger := logger.With("module", "order")
    orderLogger.Info("创建订单", "order_id", "ORD-001", "user_id", "U-123")

    // Context 感知日志（自动携带 trace_id）
    ctx := logger.ContextWithTraceID(context.Background(), "abc123def456")
    logger.InfoContext(ctx, "处理请求", "action", "create_order")

    // 动态调整级别
    if err := logger.SetLevel("debug"); err != nil {
        logger.Error("设置级别失败", logger.FieldError, err)
    }
}
```

### 多类别日志模式

```go
package main

import (
    "github.com/jinleili-zz/nsp-platform/logger"
)

func main() {
    // 文件分类输出配置
    cfg := logger.FileMultiCategoryConfig("order-service", "/var/log/order")
    // 生成：
    //   /var/log/order/access.log   - HTTP 访问日志
    //   /var/log/order/platform.log - 框架/基础设施日志
    //   /var/log/order/app.log      - 业务逻辑日志

    if err := logger.InitMultiCategory(cfg); err != nil {
        panic(err)
    }
    defer logger.SyncAll()

    // 访问日志（HTTP 请求/响应）
    logger.Access().Info("HTTP Request",
        logger.FieldHTTPMethod, "GET",
        logger.FieldHTTPPath, "/api/orders",
        logger.FieldHTTPStatus, 200,
        logger.FieldHTTPLatency, 45,
    )

    // 平台日志（框架组件）
    logger.Platform().Info("Redis 连接成功",
        logger.FieldComponent, "redis",
        "pool_size", 10,
    )

    // 业务日志（应用逻辑）
    logger.Business().Info("订单创建成功",
        "order_id", "ORD-001",
        "amount", 199.99,
    )
}
```

**多类别预设构造器**：除 `FileMultiCategoryConfig` 外，还提供：

| 函数 | 说明 |
|------|------|
| `DefaultMultiCategoryConfig(name)` | 三类全部输出到 stdout（JSON） |
| `DevelopmentMultiCategoryConfig(name)` | 三类全部输出到 stdout（console/debug，Development=true） |
| `FileMultiCategoryConfig(name, dir)` | 三类分别写到 `access.log` / `platform.log` / `app.log` |

**便捷访问**：`logger.Biz()` 是 `logger.Business()` 的别名；`logger.ForCategory(CategoryAccess)` 等可按枚举动态选择类别。初始化多类别后，全局 Logger（`GetLogger()`）会指向 Business Logger，保证 `logger.Info()` 与 `logger.Business().Info()` 行为一致。

---

## 与其他模块集成

### 与 Trace 模块集成

```go
import (
    "github.com/gin-gonic/gin"
    "github.com/jinleili-zz/nsp-platform/logger"
    "github.com/jinleili-zz/nsp-platform/trace"
)

func setupRouter() *gin.Engine {
    router := gin.New()

    // Trace 中间件会将 trace_id/span_id 写入 Context
    router.Use(trace.TraceMiddleware(trace.GetInstanceId()))

    router.GET("/api/orders", func(c *gin.Context) {
        // InfoContext 自动从 Context 提取 trace_id/span_id
        logger.InfoContext(c.Request.Context(), "查询订单列表")

        // 输出示例：
        // {"level":"info","msg":"查询订单列表","trace_id":"abc123","span_id":"def456"}
    })

    return router
}
```

### 使用 AccessLogEntry 记录访问日志

```go
import (
    "time"

    "github.com/gin-gonic/gin"
    "github.com/jinleili-zz/nsp-platform/logger"
)

func accessLogMiddleware() gin.HandlerFunc {
    return func(c *gin.Context) {
        start := time.Now()
        c.Next()

        logger.LogAccess(c.Request.Context(), &logger.AccessLogEntry{
            Method:    c.Request.Method,
            Path:      c.Request.URL.Path,
            Query:     c.Request.URL.RawQuery,
            ClientIP:  c.ClientIP(),
            Status:    c.Writer.Status(),
            BodySize:  c.Writer.Size(),
            LatencyMS: time.Since(start).Milliseconds(),
            TraceID:   logger.TraceIDFromContext(c.Request.Context()),
        })
    }
}
```

### 使用 AccessLogConfig 配置访问日志中间件

`AccessLogConfig` 提供给框架中间件适配器（Gin/Echo/Fiber 等）使用的配置项。注意：底层 `LogAccess` **不直接消费** 此配置，需由中间件适配器在构造 `AccessLogEntry` 时应用。

```go
type AccessLogConfig struct {
    SkipPaths           []string      // 跳过日志的路径（如健康检查）
    SlowRequestThreshold time.Duration // 慢请求阈值，超过则即使成功也记 warn（0=关闭）
    IncludeQuery        bool          // 是否记录查询串（默认 false，避免泄露敏感数据）
    IncludeUserAgent    bool          // 是否记录 User-Agent（默认 true）
    IncludeReferer      bool          // 是否记录 Referer（默认 false）
}
```

`DefaultAccessLogConfig()` 返回带健康检查路径白名单（`/health`、`/healthz`、`/ready`、`/readyz`、`/metrics`、`/favicon.ico`）的默认配置。

---

## SugaredLogger（printf 风格日志）

除结构化方法外，模块提供 printf 风格的 `SugaredLogger` 接口，可通过 `Logger.Sugar()` 或全局便捷函数使用：

```go
// 接口（节选）
type SugaredLogger interface {
    Debugf(format string, args ...any)
    Infof(format string, args ...any)
    Warnf(format string, args ...any)
    Errorf(format string, args ...any)
    Fatalf(format string, args ...any)

    DebugContextf(ctx context.Context, format string, args ...any)
    InfoContextf(ctx context.Context, format string, args ...any)
    WarnContextf(ctx context.Context, format string, args ...any)
    ErrorContextf(ctx context.Context, format string, args ...any)

    With(keysAndValues ...any) SugaredLogger
}
```

对应的包级便捷函数（直接调用全局 Logger）：

```go
logger.Infof("服务启动于 :%d", 8080)
logger.WarnContextf(ctx, "重试第 %d 次", retry)
```

> **建议**：新代码优先使用结构化的 `Info(msg, key, val)` 形式，便于查询与聚合；`SugaredLogger` 适合动态拼接消息或迁移存量 `fmt` 日志。

---

## Context 日志工具

除 `*Context` 系列方法外，模块还提供以下 Context 工具：

| 函数 | 说明 |
|------|------|
| `ContextWithTraceID(ctx, id)` | 将 trace_id 写入 Context |
| `ContextWithSpanID(ctx, id)` | 将 span_id 写入 Context |
| `ContextWithLogger(ctx, l)` | 将带字段的 Logger 放入 Context，供下游复用 |
| `TraceIDFromContext(ctx)` | 提取 trace_id（不存在返回空串） |
| `SpanIDFromContext(ctx)` | 提取 span_id（不存在返回空串） |
| `FromContext(ctx)` | 取出 Context 中的 Logger；未设置则返回全局 Logger |

```go
// 在入口绑定带字段的 logger，调用链中复用
orderLogger := logger.With(FieldModule, "order")
ctx = logger.ContextWithLogger(ctx, orderLogger)

// 下游任意位置取出
l := logger.FromContext(ctx)
l.Info("处理订单", "order_id", "ORD-001")
```

---

## 日志分类体系

### 三类日志说明

| 类别 | 输出文件 | 典型场景 | EnableCaller |
|------|----------|----------|--------------|
| Access | `access.log` | HTTP 请求/响应、网关流量 | false |
| Platform | `platform.log` | Redis、Asynq、SAGA、数据库 | false |
| Business | `app.log` | Handler、Service、Repository | true |

### 使用场景

```go
// Access - 记录 HTTP 流量
logger.Access().Info("HTTP Request",
    logger.FieldHTTPMethod, "POST",
    logger.FieldHTTPPath, "/api/orders",
    logger.FieldHTTPStatus, 201,
    logger.FieldHTTPLatency, 45,
    logger.FieldClientIP, "10.0.0.1",
)

// Platform - 记录基础设施事件
logger.Platform().Info("任务执行完成",
    logger.FieldComponent, "asynq",
    logger.FieldTaskType, "email:send",
    logger.FieldTaskID, "task-123",
    logger.FieldLatencyMS, 120,
)

// Business - 记录业务逻辑
logger.Business().Info("订单创建成功",
    "order_id", "ORD-001",
    "user_id", "U-123",
    "amount", 199.99,
    "payment_method", "alipay",
)
```

---

## 注意事项

### 性能提示

- 生产环境务必启用 Sampling，高 QPS 下可显著降低 I/O 压力
- **Error 及以上级别不受采样影响**：实现上通过 `errorExcludeSamplerCore` 将 Error 级别旁路到原始 Core，确保关键错误绝不丢失
- 使用 `With()` 预绑定固定字段，避免重复创建
- Error 级别的 StackTrace 开销较大，按需开启

### 常见错误

```go
// 错误：直接拼接字符串
logger.Info("用户登录: " + userID)  // 性能差，无法结构化查询

// 正确：使用字段化
logger.Info("用户登录", "user_id", userID)

// 错误：忽略 Sync 调用
func main() {
    logger.Init(cfg)
    // 缺少 defer logger.Sync()，程序退出时可能丢失日志
}

// 正确：始终 defer Sync
func main() {
    logger.Init(cfg)
    defer logger.Sync()
}
```

### 安全要点

- 不要记录敏感信息（密码、密钥、身份证号等）
- 生产环境关闭 `IncludeQuery`，避免 URL 参数泄露
- 文件输出经由 lumberjack 创建，**默认权限为 `0644`**（当前模块未暴露权限配置项）。如需更严格的 `0600`，建议通过部署侧的目录 umask 或外层日志采集代理统一收敛

---

## 标准字段常量

```go
// 通用字段
const (
    FieldService    = "service"      // 服务名
    FieldTraceID    = "trace_id"     // 追踪 ID
    FieldSpanID     = "span_id"      // Span ID
    FieldUserID     = "user_id"      // 用户 ID
    FieldRequestID  = "request_id"   // 请求 ID
    FieldModule     = "module"       // 模块名
    FieldMethod     = "method"       // 方法/函数名
    FieldPath       = "path"         // 请求路径或 RPC 方法路径
    FieldCode       = "code"         // 响应码或错误码
    FieldLatencyMS  = "latency_ms"   // 延迟(ms)
    FieldError      = "error"        // 错误信息
    FieldPeerAddr   = "peer_addr"    // 对端地址（客户端 IP / 下游服务地址）
)

// HTTP 访问日志字段
const (
    FieldHTTPMethod    = "http_method"     // HTTP 方法
    FieldHTTPPath      = "http_path"       // HTTP 路径
    FieldHTTPStatus    = "http_status"     // HTTP 状态码
    FieldHTTPLatency   = "http_latency_ms" // HTTP 延迟
    FieldHTTPQuery     = "http_query"      // HTTP 查询串（敏感，生产慎用）
    FieldClientIP      = "client_ip"       // 客户端 IP
    FieldUserAgent     = "user_agent"      // User-Agent
    FieldRequestSize   = "request_size"    // 请求体大小(字节)
    FieldResponseSize  = "response_size"   // 响应体大小(字节)
    FieldReferer       = "referer"         // Referer
)

// 平台日志字段
const (
    FieldComponent   = "component"    // 组件名
    FieldTaskType    = "task_type"    // 任务类型
    FieldTaskID      = "task_id"      // 任务 ID
    FieldQueue       = "queue"        // 队列名
    FieldWorkerID    = "worker_id"    // Worker 标识
    FieldRetryCount  = "retry_count"  // 重试次数
    FieldWorkflowID  = "workflow_id"  // 工作流/ Saga 实例 ID
    FieldStepName    = "step_name"    // 工作流步骤名
)

// 日志分类字段
const (
    FieldCategory = "category"        // 日志类别：access / platform / business
)
```
