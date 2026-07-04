# 限流 (Rate Limiting) 功能设计

**日期：** 2026-07-04  
**状态：** 待审查

## 概述

为 nsp-platform 的 HTTP server（基于 Gin）增加请求限流功能。支持基于调用方（AccessKey）和接口路径的**二维规则匹配式限流**，默认使用本地令牌桶，预留 Redis 分布式扩展接口。

## 需求摘要

1. 规则匹配式限流：通过 `(source, endpoint)` 组合定义限流规则，支持通配符兜底
2. 先本地限流，通过接口抽象支持未来平滑切换到 Redis 分布式限流
3. 作为平台/库，不持有配置文件，提供 API 给下游应用调用
4. 限流中间件放置在 Auth 之前，保护认证接口本身

## API 设计

### 包结构

```
ratelimit/
├── ratelimit.go       # Config, Store/Limiter 接口, New(), Limiter.Reload()
├── rule.go            # Rule 结构体 + 匹配引擎（内部实现）
├── extractor.go       # DefaultSourceExtractor
├── middleware.go       # GinMiddleware
└── store_local.go     # localStore 实现（基于 golang.org/x/time/rate）
```

### Config 结构体

```go
const (
    PolicyRateLimit = "rate_limit"  // 默认：当匿名源，走 source: "*" 匹配
    PolicySkip      = "skip"        // 直接放行
    PolicyReject    = "reject"      // 直接返回 429
)

type Rule struct {
    Source   string `mapstructure:"source"`    // AccessKey 或空/省略（等效 "*"）
    Endpoint string `mapstructure:"endpoint"`  // 路径，空/省略等效 "*"
    Rate     int    `mapstructure:"rate"`      // 每秒补充令牌数
    Burst    int    `mapstructure:"burst"`     // 桶容量（允许的突发流量）
}

type Config struct {
    Enabled               bool            `mapstructure:"enabled"`
    UnauthenticatedPolicy string          `mapstructure:"unauthenticated_policy"`
    SkippedPaths          []string        `mapstructure:"skipped_paths"`
    Rules                 []Rule          `mapstructure:"rules"`
    // 仅代码注入，不参与 mapstructure 反序列化
    // nil 时使用 DefaultSourceExtractor
    SourceExtractor       SourceExtractor
}
```

### 构造函数

```go
func New(cfg Config) (*Limiter, error)
func (l *Limiter) GinMiddleware() gin.HandlerFunc
func (l *Limiter) Reload(cfg Config)  // 热更新，清空旧令牌桶
func (l *Limiter) Close() error       // 预留 Redis 连接关闭
```

### Store 接口（本地↔分布式的隔离层）

```go
type Limiter interface {
    Allow() bool
}

type Store interface {
    GetLimiter(key string, rate, burst int) Limiter
}
```

- `New()` 默认使用 `localStore`（基于 `golang.org/x/time/rate.Limiter`）
- 未来新增 `NewWithStore(store Store, cfg Config)` 支持注入 Redis 实现
- 本地存储内部维护 `map[string]*rate.Limiter`，key 为 `"rule:<索引>"`

### Source 提取器

```go
type SourceExtractor func(c *gin.Context) string

func DefaultSourceExtractor() SourceExtractor
```

`DefaultSourceExtractor` 行为：
1. 先从 `auth.CredentialFromGin(c)` 取 AccessKey（依赖 auth 中间件）
2. 取不到则解析 `Authorization` 头的 `AK=<value>` 部分（纯字符串解析，不依赖 auth 包）
3. 两者都取不到返回空字符串

不做成配置项——如果应用需要自定义提取器（如从 `X-AppId` 取），通过 `Config.SourceExtractor` 字段注入（仅代码注入，不参与 mapstructure 反序列化）。

## 规则匹配引擎

### 匹配算法

对每条规则计算**特异性得分**，取最低分（最具体）的规则：

| 匹配类型 | 得分 |
|---------|------|
| 精确匹配 source | 0 |
| source 为 `"*"` 或空 | 1 |
| source 不匹配 | 跳过该规则 |
| 精确匹配 endpoint | 0 |
| endpoint 为 `"*"` 或空 | 1 |
| endpoint 不匹配 | 跳过该规则 |

总分为两者之和（0~2）。0 分最优（精确+精确）。

空字段等价于 `"*"`。

### 匹配示例

规则配置：

```yaml
rules:
  - source: "AK-A"
    endpoint: "/api/1"
    rate: 100
    burst: 200
  - source: "AK-B"
    endpoint: "/api/1"
    rate: 200
    burst: 400
  - endpoint: "/api/1"      # source 省略 = 通配
    rate: 50
    burst: 100
  - endpoint: "*"             # 全局兜底
    rate: 100
    burst: 200
```

请求匹配结果：

| 请求 | 命中规则 | 结果 |
|------|---------|------|
| AK-A → /api/1 | 规则1（0分） | 100/s, burst 200 |
| AK-B → /api/1 | 规则2（0分） | 200/s, burst 400 |
| AK-C → /api/1 | 规则3（1分） | 50/s, burst 100 |
| AK-A → /api/2 | 规则4（2分） | 100/s, burst 200 |

### 边界情况

- **无规则命中**（不应发生，建议应用配置全局兜底规则）：c.Next() 放行
- **规则未配置 Burst**：默认为 Rate 的值
- **Burst < Rate**：修正为 Rate（至少有 1 秒的容量）

## 中间件流程

### 请求处理

```
请求进入
  │
  ├── enabled == false？ → c.Next()
  │
  ├── path in SkippedPaths？ → c.Next()
  │
  ├── 提取 source（DefaultSourceExtractor）
  │     ├── 有值 → 参与规则匹配
  │     └── 空值 → 根据 unauthenticated_policy：
  │           "reject" → 429
  │           "skip"   → c.Next()
  │           "rate_limit" → 用 source="*" 参与规则匹配
  │
  ├── 规则匹配（特异性评分）
  │
  ├── store.GetLimiter("rule:<N>", rate, burst)
  │
  └── limiter.Allow()
        ├── true  → 设置 X-RateLimit-* 头，c.Next()
        └── false → 设置 X-RateLimit-* 头，429 JSON
```

### 中间件注册位置

```
Recovery → Trace → Logger → RateLimit → Auth → Handlers
```

限流在 Auth 之前，保护认证接口免受暴力调用。

### 响应格式

被限流时的响应头：

```
X-RateLimit-Limit: 100
X-RateLimit-Remaining: 0
X-RateLimit-Reset: 1
Retry-After: 1
```

响应体（对齐 auth 中间件格式）：

```json
{
    "code": 429,
    "message": "too many requests, rate limit exceeded"
}
```

## 应用侧使用示例

### 配置定义

```yaml
# 应用的 config.yaml
ratelimit:
  enabled: true
  unauthenticated_policy: "rate_limit"
  skipped_paths:
    - "/health"
  rules:
    - source: "AK-A"
      endpoint: "/api/1"
      rate: 100
      burst: 200
    - source: "AK-B"
      endpoint: "/api/1"
      rate: 200
      burst: 400
    - endpoint: "/api/1"
      rate: 50
      burst: 100
    - endpoint: "*"
      rate: 100
      burst: 200
```

### 代码集成

```go
type AppConfig struct {
    Server    ServerConfig    `mapstructure:"server"`
    RateLimit ratelimit.Config `mapstructure:"ratelimit"`
}

func main() {
    var cfg AppConfig
    loader, _ := config.New(config.Option{
        ConfigFile: "./config/config.yaml",
        Watch:      true,
    })
    loader.Load(&cfg)

    limiter, _ := ratelimit.New(cfg.RateLimit)
    defer limiter.Close()

    r := gin.New()
    r.Use(middleware.GinRecovery())
    r.Use(trace.TraceMiddleware(instanceId))
    r.Use(middleware.GinLogger())
    r.Use(limiter.GinMiddleware())           // ← 限流在 Auth 之前
    r.Use(auth.AKSKAuthMiddleware(verifier, &auth.MiddlewareOption{
        Skipper: auth.NewSkipperByPath("/health"),
    }))

    // 热更新
    loader.OnChange(func(apply func(any) error) {
        var newCfg AppConfig
        if err := apply(&newCfg); err != nil {
            return
        }
        limiter.Reload(newCfg.RateLimit)  // 即时生效，清空旧桶
    })
}
```

## 技术决策汇总

| 维度 | 选择 |
|------|------|
| 限流算法 | 令牌桶 (Token Bucket)，基于 `golang.org/x/time/rate` |
| 配置模型 | 二维规则匹配式（source + endpoint），特异性评分 |
| 中间件位置 | Recovery → Trace → Logger → **RateLimit** → Auth → Handlers |
| 未认证策略 | 可配置：rate_limit（默认）/ skip / reject |
| Source 提取 | 默认：auth context → Authorization 头解析 → 空；可注入自定义提取器 |
| 配置热更新 | 即时生效，旧令牌桶丢弃 |
| 存储抽象 | Store 接口，本地用 `map[string]*rate.Limiter`，未来注入 Redis Store |
| 包结构 | 顶层 `ratelimit/` 包，对齐 auth/trace/lock |

## 非目标（本期不做）

- 分布式限流（Redis Store 实现）
- 限流指标 / Prometheus 监控导出
- 分级配额（如按用户等级不同默认配额）
- 动态规则（运行时通过 API 增删规则）
- 请求耗时不均时的自适应限流

## 依赖

- `golang.org/x/time/rate`（标准扩展库，令牌桶实现）
- `github.com/gin-gonic/gin`（中间件接口）
- `github.com/jinleili-zz/nsp-platform/auth`（AccessKey 提取）
- `github.com/redis/go-redis/v9`（已有依赖，未来 Redis Store 使用）
