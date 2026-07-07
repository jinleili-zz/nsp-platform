# 限流 (Rate Limiting) 功能设计

**日期：** 2026-07-04  
**状态：** 待审查

## 概述

为 nsp-platform 的 HTTP server（基于 Gin）增加请求限流功能。采用**双层架构**：

- **pre-auth 层**（Auth 之前）：按 **(客户端 IP, 端点)** 组合做粗粒度体积防护（每个「IP × 端点」一个独立令牌桶），保护认证接口本身免受暴力调用；
- **post-auth 层**（Auth 之后）：按**已认证** AccessKey 做精确的按租户配额。

两层共享同一套 `(source, endpoint)` 二维规则匹配引擎与令牌桶算法，默认本地存储，通过 `Store` 接口预留 Redis 分布式扩展。

## 需求摘要

1. 规则匹配式限流：通过 `(source, endpoint)` 组合定义限流规则，支持前缀与全局通配兜底
2. 先本地限流，通过接口抽象支持未来平滑切换到 Redis 分布式限流
3. 作为平台/库，不持有配置文件，提供 API 给下游应用调用
4. **双层限流**：pre-auth 层（Auth 之前）按 **(客户端 IP, 端点)** 组合做粗粒度防护，保护认证接口本身；post-auth 层（Auth 之后）按已认证 AccessKey 做精确配额
5. pre-auth 阶段的 source 未经签名验证、**不可信**，仅用于体积防护；按租户的精确配额必须由 post-auth 层基于已认证 AK 执行
6. **活跃桶按 TTL 回收**：pre-auth 按 client IP 懒创建的桶在 IP 不再访问时必须可回收，避免内存泄漏；本地实现按空闲 TTL 过期回收，默认 10min、可关闭

## API 设计

### 包结构

```
ratelimit/
├── ratelimit.go       # Config, Store/Limiter 接口, New(), Reload()
├── rule.go            # Rule 结构体 + 匹配引擎（内部实现）
├── extractor.go       # PreAuthSourceExtractor / PostAuthSourceExtractor
├── middleware.go       # GinPreAuthMiddleware / GinPostAuthMiddleware
└── store_local.go     # localStore 实现（基于 golang.org/x/time/rate）
```

### Config 结构体

```go
const (
    PolicyRateLimit = "rate_limit"  // 默认：匿名源走 source: "*" 参与匹配
    PolicySkip      = "skip"        // 直接放行
    PolicyReject    = "reject"      // 直接返回 429
)

type Rule struct {
    Source   string `mapstructure:"source"`    // AccessKey 或空/省略（等效 "*"）
    Endpoint string `mapstructure:"endpoint"`  // 路径，支持精确 / 前缀(末尾 *) / "*"；空等效 "*"
    Rate     int    `mapstructure:"rate"`      // 每秒补充令牌数（必须 > 0）
    Burst    int    `mapstructure:"burst"`     // 桶容量（必须 > 0）
}

// PhaseConfig 描述某一层（pre-auth 或 post-auth）的规则集合。
type PhaseConfig struct {
    UnauthenticatedPolicy string   `mapstructure:"unauthenticated_policy"`
    SkippedPaths          []string `mapstructure:"skipped_paths"`         // 精确匹配 c.Request.URL.Path
    SkippedPathPrefixes   []string `mapstructure:"skipped_path_prefixes"` // 前缀匹配（HasPrefix）
    Rules                 []Rule   `mapstructure:"rules"`
}

type Config struct {
    Enabled  bool  `mapstructure:"enabled"`
    PreAuth  *PhaseConfig `mapstructure:"pre_auth"`   // nil = 不启用 pre-auth 层
    PostAuth *PhaseConfig `mapstructure:"post_auth"`  // nil = 不启用 post-auth 层
    // 活跃桶空闲回收 TTL（详见「活跃桶回收」一节）。
    // 零值（未配置）→ 归一化为默认 10min；正值 → 用该值；负值 → 显式关闭回收
    BucketIdleTTL time.Duration `mapstructure:"bucket_idle_ttl"`
    // 仅代码注入，不参与 mapstructure 反序列化
    // nil 时 pre/post 各自使用默认提取器
    PreAuthSourceExtractor  SourceExtractor
    PostAuthSourceExtractor SourceExtractor
    // 可选；非 nil 时用于配置归一化告警（如 burst<rate 修正），nil 时静默归一化
    Logger logger.Logger
}
```

### 构造函数

```go
// RateLimiter 是限流总控：持有 store、编译后的规则表、两层中间件。
// 命名：结构体用 RateLimiter、接口保留 Limiter（见 Store 接口），避免同包同名冲突。
func New(cfg Config) (*RateLimiter, error)                   // 校验失败（rate/burst 非法等）返回 error
func (l *RateLimiter) GinPreAuthMiddleware() gin.HandlerFunc  // 注册在 Auth 之前
func (l *RateLimiter) GinPostAuthMiddleware() gin.HandlerFunc // 注册在 Auth 之后
func (l *RateLimiter) Reload(cfg Config) error               // 热更新；先校验后替换（见下）
func (l *RateLimiter) Close() error                          // 停止 localStore 的 cleanup goroutine；预留 Redis 连接关闭
```

`Reload` 的原子性契约：**先对全部新规则做校验，任一条非法即返回 error 且不动现有状态**；校验通过后构建新的规则表与 limiter 视图，再一次性原子替换。失败时旧配置完全保持生效。

`New` 与 `Reload` 在构建规则前统一校验每条 `Rule`：

- `rate < 0` / `rate == 0` → error（`rate==0` 会让桶耗尽后永久拒绝）
- `burst <= 0` → error（`burst<=0` 会让 `reserveN` 中 `n <= burst` 恒 false，立即全拒）
- `burst < rate` → 自动修正为 `rate`（至少 1 秒容量）；`Config.Logger` 非 nil 时通过 `Warn` 告警，nil 时静默归一化
- `burst` 未配置（零值）→ 默认取 `rate`
- **重复规则**：同一层内 `(source, endpoint)` 键完全相同 → error；前缀重叠（如 `/api/*` 与 `/api/1`）属正常特异性别，不报

> 校验依据：`golang.org/x/time/rate.NewLimiter` 对零/负值不 panic、只静默存储，因此必须在封装层拦截，避免手误配置无声拉闸。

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
- **key 为内容寻址**：`rl:<phase>:<source>:<endpoint>`，而非规则索引——保证规则重排后桶的语义稳定（分布式 Store 通常不清空）

**`GetLimiter` 更新契约（实现必须遵守）**：对同一 `key`，若传入的 `rate`/`burst` 与该 key 现有 limiter 不同，必须更新其参数（`localStore` 用 `rate.Limiter.SetLimit`/`SetBurst`）并保留已累积令牌——否则 `Reload` 改了某规则的 rate 会被忽略。故 key 不含 rate/burst，靠此契约传播变更。此外每次 `GetLimiter` 命中（含新建）必须刷新该桶的 `lastUsed`，供 TTL 回收判定活跃度（见「活跃桶回收」）。

**`localStore` 并发模型**（pre-auth 的 source 含动态 client IP，无法在 `New`/`Reload` 时穷举预创建，必须支持懒创建）：

- **规则表**：`atomic.Pointer[compiledRules]` 持有编译后的规则数组；`Reload` 构建新表后原子替换，热路径无锁读
- **活跃 limiter**：`sync.Map[string]*bucketEntry`（`bucketEntry` 见「活跃桶回收」），按内容寻址 key 存放；`GetLimiter` 用 `LoadOrStore` 懒创建首次出现的 key（如新 client IP），并按上面的契约更新已有桶的 rate/burst、刷新 `lastUsed`
- `Reload` 不清空 `sync.Map`，仅替换规则表；rate/burst 变化的桶按契约 `SetLimit/SetBurst` 原地更新（保留累积令牌，不打断在途流量）

> 这样 post-auth 的有限 AK 集与 pre-auth 的无限 IP 集走同一套懒创建路径，无需分别处理。

> 命名说明：本设计的"本地默认 + 可注入分布式 Store"是 nsp-platform 中**新引入**的后端切换模式（`lock` 包仅有 `Client`/`Lock` 且只支持 Redis、无本地后端，不构成可套用的先例）。

**活跃桶回收（TTL）**

pre-auth 的 source 含动态 client IP，集合可能无界（公网伪造 / NAT / 一次性访问）。若活跃桶只懒创建、永不删除，则不再访问的 IP 其桶会永久驻留 → 内存泄漏。`localStore` 按 TTL 回收空闲桶：

- **数据结构**：`sync.Map` 的 value 从裸 `*rate.Limiter` 包一层 `bucketEntry`：

  ```go
  type bucketEntry struct {
      limiter  *rate.Limiter
      lastUsed atomic.Int64  // unix nano；GetLimiter 热路径 atomic.Store，回收扫描 atomic.Load，无锁
  }
  ```

- **回收机制**：`BucketIdleTTL > 0` 时，`New` 启动一个 cleanup goroutine，按 `interval = TTL/2` 周期扫描 `sync.Map`，删除 `lastUsed < now - TTL` 的桶（`Range` + `Delete`，sync.Map 保证并发安全）。`GetLimiter` 每次命中（含新建）刷新 `lastUsed`，故活跃桶不会被误删；与并发 `Delete` 的竞态由 `LoadOrStore` 自然兜底（被删后下次重建）。
- **配置语义**（`Config.BucketIdleTTL`）：
  - 零值（未配置）→ `New`/`Reload` 归一化为默认 `10 * time.Minute`（**开箱即安全**，防"忘了配仍泄漏"）
  - 正值 → 按该 TTL 回收
  - 负值（如 `-1s`）→ 显式关闭回收（不启动 cleanup goroutine，保持"永不删除"行为）

  > 用负值而非 `0` 作关闭 sentinel：mapstructure 下"未配置"与"显式 0"同为零值、无法区分，负值无歧义。
- **生命周期**：cleanup goroutine 在 `New` 时启动、`Close()` 时通过 `stopCh` 停止——`Close` 因此从"预留 Redis 关闭"获得实际职责。
- **影响范围**：
  - 与 `Reload` 的交互——Reload 不清空 `sync.Map`；若 `BucketIdleTTL` 发生变化，停止旧 cleanup goroutine 并按新值（含零值归一化）决定是否启动新的、按 `TTL/2` 重算 interval
  - 两层统一生效——localStore 为两层共用，post-auth 的 AK 桶空闲超 TTL 也会被删（AK 集合有限、影响可忽略；下次该 AK 来重建，令牌从满桶开始，偏宽松不误拒）
  - **key 不变**——仍是 `rl:<phase>:<source>:<endpoint>`
- **扫描间隔不暴露配置**：内部取 `TTL/2`，权衡回收及时性与扫描开销（条目数与不同 source 数成正比），避免配置项膨胀

### Source 提取器

```go
type SourceExtractor func(c *gin.Context) string

// pre-auth 层默认：auth.AccessKeyFromGin(c) → c.ClientIP() → ""
// 注意：此阶段 AK 未经签名验证，不可信，仅用于体积防护
func PreAuthSourceExtractor() SourceExtractor

// post-auth 层默认：auth.CredentialFromGin(c).AccessKey → ""
// 不回退裸 Authorization 头——post-auth 的语义是"按已认证 AK 配额"，
// 回退未验证的裸头会让伪造 AK 命中按租户配额的规则，破坏信任边界。
// 空值（未认证 / Auth skip 路径）交给 unauthenticated_policy 处理。
func PostAuthSourceExtractor() SourceExtractor
```

两层 source 来源不同，是其职责划分的核心：

| 层 | 时机 | source 来源 | 可信度 |
|----|------|------------|--------|
| pre-auth | Auth 之前 | 裸 `Authorization` 头的 AK（`auth.AccessKeyFromGin`），取不到回退 `c.ClientIP()` | **不可信**（未验证签名） |
| post-auth | Auth 之后 | `auth.CredentialFromGin(c)` 的已认证 AK，取不到返回空（**不回退裸头**） | 可信（已通过 Auth） |

`auth.AccessKeyFromGin` 为 `auth` 包**待新增的导出函数**（复用其私有 `parseAuthHeader`，正确处理 `NSP-HMAC-SHA256 AK=<ak>, Signature=<sig>` 的 scheme 与 `, ` 分隔符），供本包与 `Verifier` 共用，避免解析逻辑分叉。

应用若需自定义提取（如从 `X-AppId` 取），通过 `Config.PreAuthSourceExtractor` / `PostAuthSourceExtractor` 注入（仅代码注入，不参与 mapstructure）。

> **部署注意（pre-auth 的 client IP）**：`c.ClientIP()` 在反向代理后读取 `X-Forwarded-For`，必须正确配置 Gin 的 `r.SetTrustedProxies(...)`；否则攻击者伪造该头即可绕过 pre-auth 的 IP 限流。仅在可信网络内时该风险才可控。

## 规则匹配引擎

### 匹配算法

对每条规则计算**特异性得分**，取最低分（最具体）的规则；**同分取配置顺序中的首条**（不依赖 map 迭代序，保证结果确定）：

| 匹配类型 | 得分 |
|---------|------|
| 精确匹配 source | 0 |
| source 为 `"*"` 或空 | 1 |
| source 不匹配 | 跳过该规则 |
| 精确匹配 endpoint | 0 |
| endpoint 前缀匹配（末尾 `*`，如 `/api/*`） | 1 |
| endpoint 为 `"*"` 或空 | 2 |
| endpoint 不匹配 | 跳过该规则 |

总分为两者之和（0~3）。0 分最优（精确 source + 精确 endpoint）。

空字段等价于 `"*"`。endpoint 末尾 `*` 视为前缀匹配（`/api/*` 匹配 `/api/1`、`/api/v1/x`，但不匹配 `/api` 本身）。

### 匹配示例

post-auth 规则配置：

```yaml
post_auth:
  rules:
    - source: "AK-A"
      endpoint: "/api/1"      # 精确 + 精确
      rate: 100
      burst: 200
    - source: "AK-B"
      endpoint: "/api/*"      # 精确 source + 前缀 endpoint
      rate: 200
      burst: 400
    - endpoint: "/api/*"      # 通配 source + 前缀 endpoint
      rate: 50
      burst: 100
    - endpoint: "*"           # 全局兜底
      rate: 100
      burst: 200
```

请求匹配结果（post-auth 层，source 为已认证 AK）：

| 请求 | 命中规则 | 得分 | 结果 |
|------|---------|------|------|
| AK-A → /api/1 | 规则1 | 0 | 100/s, burst 200 |
| AK-B → /api/2 | 规则2 | 1 | 200/s, burst 400 |
| AK-C → /api/2 | 规则3 | 2 | 50/s, burst 100 |
| AK-A → /other | 规则4 | 3 | 100/s, burst 200 |

pre-auth 层规则通常以 endpoint 维度为主、source 多用 `*`（因 pre-auth source 不可信）：

```yaml
pre_auth:
  unauthenticated_policy: rate_limit
  rules:
    - endpoint: "/auth/*"     # 认证端点收紧
      rate: 20
      burst: 40
    - endpoint: "*"           # 全局体积上限
      rate: 500
      burst: 1000
```

### 边界情况

- **某层未配置（`PreAuth`/`PostAuth` 为 nil）**：该层中间件直接 `c.Next()`
- **无规则命中**（建议配置全局兜底）：`c.Next()` 放行
- **规则未配置 Burst（零值）**：默认取 `Rate`
- **Burst < Rate**：修正为 `Rate`（至少 1 秒容量）
- **rate < 0 / rate == 0 / burst <= 0**：`New`/`Reload` 返回 error，拒绝构建
- **`BucketIdleTTL` 未配置（零值）**：归一化为默认 10min（开箱即安全，启动 cleanup goroutine）
- **`BucketIdleTTL` 为负值**：显式关闭回收，cleanup goroutine 不启动
- **被回收的桶再次访问**：`GetLimiter` 重建，令牌从满桶开始（令牌桶语义偏宽松，不会误拒）

## 中间件流程

> **SkippedPaths 匹配语义**（两层一致）：`SkippedPaths` 按 `c.Request.URL.Path` **精确**匹配、`SkippedPathPrefixes` 按 **前缀**匹配，对齐 `auth.NewSkipperByPath` / `NewSkipperByPathPrefix`，大小写敏感。

### pre-auth 层（Auth 之前）

```
请求进入 GinPreAuthMiddleware
  │
  ├── enabled == false 或 PreAuth == nil？ → c.Next()
  ├── path 命中 PreAuth.SkippedPaths / SkippedPathPrefixes？ → c.Next()
  ├── 提取 source（PreAuthSourceExtractor：裸头 AK → client IP → ""）
  │     └── 空值（连 IP 都拿不到）→ 按 unauthenticated_policy 处理
  ├── 规则匹配（特异性评分，仅 PreAuth.Rules）
  ├── store.GetLimiter("rl:pre:<src>:<ep>", rate, burst)
  └── limiter.Allow()
        ├── true  → 设 X-RateLimit-Limit / Retry-After，c.Next()
        └── false → 设 X-RateLimit-Limit / Retry-After，c.AbortWithStatusJSON(429, body)
```

### post-auth 层（Auth 之后）

```
请求进入 GinPostAuthMiddleware
  │
  ├── PostAuth == nil？ → c.Next()
  ├── path 命中 PostAuth.SkippedPaths / SkippedPathPrefixes？ → c.Next()
  ├── 提取 source（PostAuthSourceExtractor：已认证 AK → ""，不回退裸头）
  │     └── 空值 → 按 unauthenticated_policy 处理
  │           "reject" → 429
  │           "skip"   → c.Next()
  │           "rate_limit" → 用 source="*" 参与匹配
  ├── 规则匹配（特异性评分，仅 PostAuth.Rules）
  ├── store.GetLimiter("rl:post:<src>:<ep>", rate, burst)
  └── limiter.Allow()
        ├── true  → 设 X-RateLimit-Limit / Retry-After，c.Next()
        └── false → 设 X-RateLimit-Limit / Retry-After，c.AbortWithStatusJSON(429, body)
```

> **post-auth `unauthenticated_policy` 语义**：能到 post-auth 的请求要么 Auth 通过、要么命中 Auth skip；Auth **失败**的请求已被 Auth 中间件 401 拦截、到不了 post-auth。故 post-auth 的"未认证"实际只覆盖 Auth skip 路径——它不会像 pre-auth 那样处理匿名洪流，配置时应理解为"对 skip 路径的补充策略"。

### 中间件注册位置

```
Recovery → Trace → Logger → PreRateLimit → Auth → PostRateLimit → Handlers
```

pre-auth 在 Auth 之前，保护认证接口；post-auth 在 Auth 之后，基于可信 AK 执行配额。

### 响应格式

被限流时的响应头（令牌桶语义下 `Remaining`/`Reset` 难以精确，故不承诺，仅设 `Limit` 与 `Retry-After`）：

```
X-RateLimit-Limit: 100
Retry-After: 1
```

`Retry-After` 按被拒规则的 `rate` 计算：`max(1, ceil(1/rate))` 秒（令牌桶每 `1/rate` 秒补充一个令牌；HTTP 头为整数秒，下界 1）。如 `rate=100` → `Retry-After: 1`。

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
  bucket_idle_ttl: "10m"     # 活跃桶空闲 10min 回收；负值如 "-1s" 关闭；不写则默认 10min
  pre_auth:
    unauthenticated_policy: "rate_limit"
    skipped_paths:
      - "/health"
    rules:
      - endpoint: "/auth/*"     # 收紧认证端点
        rate: 20
        burst: 40
      - endpoint: "*"           # 全局体积上限
        rate: 500
        burst: 1000
  post_auth:
    unauthenticated_policy: "skip"   # 已到此处仍未认证（Auth skip 的路径）→ 放行
    rules:
      - source: "AK-A"
        endpoint: "/api/1"
        rate: 100
        burst: 200
      - source: "AK-B"
        endpoint: "/api/*"
        rate: 200
        burst: 400
      - endpoint: "/api/*"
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

    limiter, err := ratelimit.New(cfg.RateLimit)
    if err != nil {
        log.Fatal(err)
    }
    defer limiter.Close()

    r := gin.New()
    r.Use(middleware.GinRecovery())
    r.Use(trace.TraceMiddleware(instanceId))
    r.Use(middleware.GinLogger())
    r.Use(limiter.GinPreAuthMiddleware())   // ← Auth 之前：粗粒度防护
    r.Use(auth.AKSKAuthMiddleware(verifier, &auth.MiddlewareOption{
        Skipper: auth.NewSkipperByPath("/health"),
    }))
    r.Use(limiter.GinPostAuthMiddleware())  // ← Auth 之后：按已认证 AK 配额

    // 热更新：仅当 ratelimit 配置实际变化时才 Reload
    loader.OnChange(func(apply func(any) error) {
        var newCfg AppConfig
        if err := apply(&newCfg); err != nil {
            return
        }
        if reflect.DeepEqual(newCfg.RateLimit, cfg.RateLimit) {
            return // 无关字段变更，跳过，避免清空在途桶
        }
        if err := limiter.Reload(newCfg.RateLimit); err != nil {
            log.Printf("ratelimit reload failed, keep old config: %v", err)
            return
        }
        cfg.RateLimit = newCfg.RateLimit
    })
}
```

## 技术决策汇总

| 维度 | 选择 |
|------|------|
| 限流算法 | 令牌桶 (Token Bucket)，基于 `golang.org/x/time/rate` |
| 配置模型 | 二维规则匹配式（source + endpoint），特异性评分 + 配置序 tie-break |
| endpoint 匹配 | 精确 / 前缀（末尾 `*`）/ 全局 `*`，三档评分 |
| 架构 | 双层：pre-auth（端点/IP 防护）+ post-auth（已认证 AK 配额） |
| 中间件位置 | Recovery → Trace → Logger → **PreRateLimit** → Auth → **PostRateLimit** → Handlers |
| Source 提取 | pre-auth：裸头 AK → client IP（不可信）；post-auth：仅已认证 AK（不回退裸头）；均可注入 |
| 响应头 | 仅 `X-RateLimit-Limit` + `Retry-After`（接口保持 `Allow() bool`） |
| 参数校验 | `rate<0`/`rate==0`/`burst<=0` 在 `New`/`Reload` 报错 |
| 配置热更新 | `Reload` 先全量校验、再原子替换，返回 error；桶按 `(phase,source,endpoint)` 内容寻址，rate/burst 变更经 SetLimit/SetBurst 原地更新 |
| 存储抽象 | `Store` 接口；本地规则表 `atomic.Pointer` + 活跃桶 `sync.Map` 懒创建；未来注入 Redis Store |
| 活跃桶回收 | TTL 过期：`bucketEntry{limiter,lastUsed}` + cleanup goroutine 按 `TTL/2` 扫描删除空闲桶；默认 10min（零值归一化），负值关闭；防 pre-auth 的 IP 维度内存泄漏 |
| 跳过匹配 | `SkippedPaths` 精确 + `SkippedPathPrefixes` 前缀，按 `URL.Path`，对齐 auth Skipper |
| 性能代价 | 双层各一次规则匹配 + `Allow`，热路径开销约为单层两倍（分层的必然代价） |
| 包结构 | 顶层 `ratelimit/` 包（新模式，非套用 lock） |

## 非目标（本期不做）

- 分布式限流（Redis Store 实现）
- 限流指标 / Prometheus 监控导出
- 分级配额（如按用户等级不同默认配额）
- 动态规则（运行时通过 API 增删规则）
- 请求耗时不均时的自适应限流
- 精确的 `X-RateLimit-Remaining` / `Reset`（令牌桶语义下难精确，本期不承诺）
- 小于 1 QPS 的限流（`Rule.Rate` 为 int，不支持如 0.5 QPS；如需可未来改为 `rate.Limit`）

## 依赖

- `golang.org/x/time/rate`（标准扩展库，令牌桶实现）
- `github.com/gin-gonic/gin`（中间件接口）
- `github.com/jinleili-zz/nsp-platform/auth`（**待新增导出** `AccessKeyFromGin`，复用其 AK 解析；post-auth 层使用 `CredentialFromGin`）
- `github.com/jinleili-zz/nsp-platform/logger`（可选；`Config.Logger` 用于配置归一化告警）
- `github.com/redis/go-redis/v9`（已有依赖，未来 Redis Store 使用）
