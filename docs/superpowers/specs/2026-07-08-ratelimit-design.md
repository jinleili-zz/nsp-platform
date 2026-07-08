# NSP Platform 单实例 API 限流设计（基于 golang.org/x/time/rate）

> 本设计取代 `2026-07-07-ratelimit-design.md`。旧版本采用「自行用标准库实现令牌桶 + 通配符路径匹配 + 限流日志采样 + 自定义响应回调」的完备方案；本次按「尽量简单」的要求重做：改用官方 `golang.org/x/time/rate`，砍掉日志采样、自定义回调等非必要机制。路径通配符保留但大幅简化为「仅末尾前缀 `*` + 精确优先」的轻量版（不支持中间/跨段通配）。

## 背景

NSP Platform 是一个内部基础平台，为应用提供日志、鉴权、分布式锁、分布式事务等公共能力。为防止个别 API 接口被异常请求打爆，需要新增限流功能。系统特点决定了它可以做得很简单：内部系统不面向互联网、请求方个位数、只有个别 API 需要限流。

## 目标

- 实现基于**单实例**的 **API 维度**限流。
- 不区分请求 method，不区分请求方（A/B/C 共享同一配额，而非各自独立）。
- 支持**配置热更新**。
- 基于 official `golang.org/x/time/rate` 实现，不自行造轮子。

## 非目标

- 不做分布式限流（多实例之间不共享限流状态）。
- 不做用户维度的限流。
- 不做 method 维度的限流。
- 不做复杂路径通配符：仅支持末尾前缀通配 `*`（如 `/api/v1/batch/*`），不支持中间通配（`/api/*/b`）、跨段通配（`**`）或正则。
- 不做限流日志采样（每次命中都记一条 warn）。

## 设计决策

| 决策项 | 选择 | 说明 |
|--------|------|------|
| 限流算法 | 令牌桶（`golang.org/x/time/rate`） | 官方实现，并发安全，允许突发，适合内部系统 |
| 路径匹配 | 精确优先 + 末尾前缀通配（最长前缀） | 精确规则走 `map[path]` O(1) 查找；未命中再遍历通配规则取最长前缀命中 |
| 速率单位 | 每秒 QPS | 与 `x/time/rate` 原生单位（tokens/sec）一致，无需换算 |
| 响应方式 | 固定 429 JSON | 与 `auth` 中间件错误风格一致 |
| 热更新 | `UpdateRules` 整体重建 | 校验全过才替换；新桶满额，令牌重置 |
| 自定义回调 | 不提供 | 不要 `OnLimited`、不要 `Skipper`，中间件签名只接收 `limiter` |
| 日志 | 每次命中记一条 warn | 命中频率本身很低，不做采样 |
| 并发模型 | `map + sync.RWMutex` | 读路径读锁护住 map 与通配切片查找，`rate.Limiter` 自身并发安全 |

## 模块结构

新增顶层目录 `ratelimit/`，作为包 `github.com/jinleili-zz/nsp-platform/ratelimit`：

```text
ratelimit/
  rule.go            // Rule 定义 + validateRules
  limiter.go         // Limiter + NewLimiter + UpdateRules + Allow
  middleware.go      // Gin 中间件（默认 429 响应）
  ratelimit_test.go  // 核心单元测试与并发测试
  middleware_test.go // 中间件测试（httptest）
```

## Rule 与校验

```go
// Rule 定义一条限流规则（精确路径或末尾前缀通配）。
type Rule struct {
    Path  string // 精确路径或末尾前缀通配，如 "/api/v1/expensive" 或 "/api/v1/batch/*"，不能为空
    Rate  int    // 每秒允许的请求数（QPS），必须 > 0；仅支持整数 QPS（≥1），不支持 0.5 等亚秒级速率
    Burst int    // 瞬时突发上限，必须 > 0
}
```

`validateRules(rules []Rule) error` 逐条 + 整体校验，任一非法即返回 error：

- `Path` 经 `strings.TrimSpace` 后不能为空，且必须以 `/` 开头（Gin 的 `c.Request.URL.Path` 总带前导 `/`，否则配置永远匹配不到）。
- 若 `Path` 含 `*`，则 `*` 必须唯一且位于末尾，且去掉 `*` 后的前缀以 `/` 结尾（保证通配对齐路径段边界）。合法：`/api/v1/batch/*`、`/api/v1/*`、`/*`；非法：`/api/*/batch`（中间）、`/api/v1**`（多个）、`/apiv1*`（前缀不以 `/` 结尾）。
- `Rate > 0`。**必须严格大于 0**——`rate.Limit(0)` 在 `x/time/rate` 里有「不限流」的特殊语义，误传 0 会静默放开，必须在校验里挡住。
- `Burst > 0`（`rate.NewLimiter` 要求 burst ≥ 1，一致）。
- 同一批 `rules` 内 `Path` 不能重复。

**路径匹配**（两遍查找，精确优先）：

1. **精确查找**：先在 `limiters[path]` 中查；命中即用其 limiter。
2. **通配查找**：精确未命中时，遍历所有通配规则，找出 `strings.HasPrefix(path, prefix)` 成立者，取 **prefix 最长**的一条（更具体的通配优先）；命中即用其 limiter。
3. **都未命中** → 不限流。

匹配对象是 `c.Request.URL.Path`（Gin 已做 URL 解码），大小写敏感，不归一化尾部斜杠 / `path.Clean`（`/api/v1/x` 与 `/api/v1/x/` 视为不同路径）。精确规则与通配规则可在同一配置中混用；通配规则的 prefix 取自 `Path` 去掉末尾 `*`（如 `/api/v1/batch/*` → prefix `/api/v1/batch/`）。

**通配边界**：因 prefix 带尾斜杠，`/api/v1/batch/*` 匹配 `/api/v1/batch/foo`、`/api/v1/batch/foo/bar`，但**不匹配** `/api/v1/batch`（无尾斜杠——那需单独配精确规则 `/api/v1/batch`）。`/*` 合法，prefix 为 `/`，匹配所有以 `/` 开头的路径（全局兜底，慎用）。

## Limiter 核心

```go
type Limiter struct {
    mu        sync.RWMutex
    limiters  map[string]*rate.Limiter // 精确规则，key = Rule.Path
    wildcards []wildcardEntry          // 通配规则
}

// wildcardEntry 表示一条末尾前缀通配规则。
type wildcardEntry struct {
    prefix  string         // 去掉末尾 * 后的前缀，如 "/api/v1/batch/"
    limiter *rate.Limiter
}
```

### `NewLimiter(rules []Rule) (*Limiter, error)`

1. 调 `validateRules`，任一非法则返回 error。
2. 全过后遍历规则：精确规则（`Path` 不含 `*`）建 `rate.NewLimiter(rate.Limit(r.Rate), r.Burst)` 装入 `limiters` map；通配规则（`Path` 以 `*` 结尾）建 limiter 并 strip 末尾 `*` 得 prefix，装入 `wildcards` 切片。
3. 新桶初始即满（令牌数 = `Burst`），即启动时允许一次完整突发。

**空规则集语义**：`rules` 为 `nil` 或空切片时 `validateRules` 通过，`NewLimiter` 返回成功，`Allow` 对任意 path 都返回 `true`（即"不限流"）。内部 `limiters` 始终初始化为非空 map（即便无规则）——注意 Go 中对 `nil` map 查找本就返回零值不会 panic，这里用非空 map 纯属防御性与语义清晰。`UpdateRules(nil)` / `UpdateRules([])` 同理，替换后变为不限流。

### `Allow(path string) bool`

1. `RLock`。
2. **精确查找**：若 `limiters[path]` 命中，取出该 `*rate.Limiter` 指针，`RUnlock`，调其 `Allow()` 返回。
3. **通配查找**：精确未命中时，遍历 `wildcards`，记录所有 `strings.HasPrefix(path, e.prefix)` 中 prefix 最长者的 limiter 指针；`RUnlock`。
   - 找到 → 调其 `Allow()` 返回。
   - 都未命中 → 返回 `true`（不限流）。

读锁只护住「查 map + 遍历通配」这一下，**不嵌套 `rate.Limiter` 自己的锁**：先取出指针释放读锁，再调 `Allow()`。精确路径仍是 O(1)；通配查找为 O(w)（w = 通配规则数，个位数，可忽略）。

### `UpdateRules(rules []Rule) error`（热更新）

1. **离线校验**：先不上锁，调 `validateRules`。任一非法则直接返回 error，旧规则原样保留。
2. **构建新 map + 新通配切片**：全过后，精确规则建新 limiter 装入新 `limiters` map，通配规则 strip `*` 得 prefix 装入新 `wildcards` 切片。通配切片无需排序（Allow 取最长前缀，顺序无关）。
3. **原子替换**：`Lock` → 用新 map 和新切片整体替换 `limiters` / `wildcards` 两字段 → `Unlock`。

即「整体重建、令牌重置」：每次热更新后所有桶（精确与通配）重新装满。考虑到改配置是低频运维操作，影响可忽略。

### 关键正确性点

- **原子性**：校验在加锁前完成，校验失败时旧 map 完好无损；替换只是给 `limiters` 字段重新赋值，瞬间完成。
- **热更新与在途请求**：替换瞬间，正在执行 `Allow` 的 goroutine 可能持有旧 limiter 的指针——这没问题，旧 limiter 在 GC 前仍可用，那次请求照常判定。
- **并发安全**：`rate.Limiter` 自身并发安全；`RWMutex` 护 `limiters` map 与 `wildcards` 切片的读写（两者在同一 `UpdateRules` 中一起替换，`Allow` 持读锁期间看到的是一致快照）。

## Gin 中间件

```go
func GinMiddleware(limiter *Limiter) gin.HandlerFunc
```

签名只接收 `limiter`（不提供 `Skipper`、不提供 `OnLimited`）。行为：

1. `path := c.Request.URL.Path`。
2. `limiter.Allow(path)` 为 `true` → `c.Next()` 放行。
3. 为 `false`（命中限流）：
   1. 写默认 429 响应；
   2. 记一条 warn 日志；
   3. `c.Abort()`（确保后续中间件如鉴权、以及 handler 不执行）。

**默认响应**（对齐 `auth` 的 `c.JSON(status, gin.H{"code","message"})`）：

```go
c.JSON(http.StatusTooManyRequests, gin.H{
    "code":    http.StatusTooManyRequests,
    "message": "rate limit exceeded",
})
```

**warn 日志**（每次命中都记，trace_id 由 context 自动注入，不要手填 `logger.FieldTraceID`）：

```go
logger.WarnContext(c.Request.Context(), "rate limit exceeded",
    logger.FieldHTTPPath, path,
    logger.FieldHTTPMethod, c.Request.Method,
    logger.FieldClientIP, c.ClientIP(),
)
```

**突发拒绝时的日志兜底**：限流包自身不做日志采样（见「非目标」），每次命中即一条 warn。但生产环境 `logger.DefaultConfig` 默认开启 zap leveling 采样（每秒前 100 条全记、之后约 1/10），突发拒绝产生的 warn 会自动被 logger 这层收敛，不会刷屏——这是项目既有能力，限流 warn 自动受益，无需额外处理。

## 中间件注册顺序

在 `examples/server/main.go` 中，限流中间件插在 **Logger 之后、Auth 之前**：

```
1. Recovery
2. Trace              ← 注入 trace_id（warn 能带上的前提）
3. Logger
4. RateLimit          ← 新增
5. AK/SK Auth
```

理由：限流在 `Trace` 之后（被拒请求的 warn 能带 trace_id），在 `Auth` 之前（被限流的请求不白白跑签名验证）。

中间件不提供 `Skipper`，限流覆盖所有请求；`/health`、`/healthz` 等探活路径只要不被任何规则命中即自动放行。注意：若配了覆盖它们的通配规则（如 `/*`），探活路径也会被限流——无 Skipper 可豁免，配置时勿把探活路径纳入通配范围。

## 配置与示例接入

`examples/server` 当前不接 config 包，采用**静态接入**：硬编码几条规则，`NewLimiter` 后挂中间件演示 429 效果。

```go
limiter, err := ratelimit.NewLimiter([]ratelimit.Rule{
    {Path: "/api/v1/expensive", Rate: 5,  Burst: 10},  // 精确
    {Path: "/api/v1/batch/*",   Rate: 20, Burst: 50}, // 通配：batch 下所有子路径共享配额
})
if err != nil {
    panic("failed to create rate limiter: " + err.Error())
}
// 顺序：Recovery → Trace → Logger → RateLimit → Auth
r.Use(ratelimit.GinMiddleware(limiter))
```

热更新的正确性由单元测试覆盖 `UpdateRules`。真实业务服务接入 config 时，自行在 `loader.OnChange` 回调里调 `limiter.UpdateRules(cfg.RateLimit.Rules)`（参照 `examples/config-example` 范式），限流包本身不绑定 config 来源。

**防抖由业务方负责**：`UpdateRules` 每次都「整体重建 + 令牌重置」，不做去重或节流。若配置源频繁抖动（`OnChange` 反复触发），调用方应自行对比新旧规则、仅在实际变化时才调用 `UpdateRules`，避免无谓重建导致令牌反复重置。

## 错误处理

- `NewLimiter` 失败：示例中 `panic`；业务方可改为记日志 + 降级（如不挂限流中间件）。
- `UpdateRules` 失败：返回 error，**旧规则继续生效**，调用方记 error 日志即可。
- 中间件：无 error 返回路径，命中即 429。

## 测试策略

`ratelimit_test.go`：

- `validateRules`：空 path、`Rate <= 0`、`Burst <= 0`、重复 path、通配 `*` 非末尾 / 多于一个 / 前缀不以 `/` 结尾、合法（精确与通配混用）通过。
- `NewLimiter`：合法规则构造成功；非法规则返回 error；精确规则入 `limiters`、通配规则入 `wildcards`。
- `Allow`：未命中 path 不限流（true）；命中后 burst 内放行、超限拒绝、`time.Sleep` 后随速率恢复；**通配命中**（`/api/v1/batch/*` 匹配子路径、不匹配无尾斜杠的 `/api/v1/batch`）；**优先级**（精确优先于通配、两通配取最长前缀）；**共享配额**（同通配下不同子路径互相消耗同一桶）。
- `UpdateRules`：合法替换生效（令牌重置为满，可立即放过 burst 个请求）；含通配规则的重建；非法时旧规则保留（仍按旧规则限流）；`-race` 下并发 `Allow` + `UpdateRules` 安全。

`middleware_test.go`（`httptest`）：

- 未限流请求返回 200。
- 超限请求返回 429，body 为 `{"code":429,"message":"rate limit exceeded"}`。
- 被限流后 `c.Abort()` 生效：后续 handler 未执行（用一个会翻转标志位的 handler 验证标志位未变）。
- 不同 path 各自独立计数，互不干扰。
- 通配规则覆盖：`/api/v1/batch/*` 限流时，其子路径超限也返回 429，且同前缀下多个子路径共享同一配额。

warn 日志的「每次命中都记」不强制单测（验证需 logger 测试钩子，增加复杂度），靠代码审查保证。

不依赖 PostgreSQL / Redis；纯内存，`go test ./ratelimit -race` 即可。

## 依赖

- 核心限流逻辑使用 `golang.org/x/time/rate`（**从 indirect 提升为直接依赖**）+ Go 标准库（`sync`、`net/http`、`strings` 等）。
- `GinMiddleware` 复用项目已有的 `github.com/gin-gonic/gin` 与 `github.com/jinleili-zz/nsp-platform/logger`，不引入新的第三方依赖。

## 限制

- 单实例限流：多实例部署时总限流配额会随实例数翻倍（N 个实例 = N 倍总通过量）。
- 限流状态保存在进程内存中，实例重启后重置。
- 热更新采用整体重建，更新瞬间令牌重置为满（低频运维操作，可接受）。
- 仅支持整数 QPS（≥1），不支持亚秒级速率（如 0.5 QPS）。
- 429 响应不带 `Retry-After` 头（为保持 `Allow()` 瞬时判定的简单性，未引入 `rate.Reservation` 计算重试延时）；客户端需自行实现退避重试。
- 仅支持末尾前缀通配 `*`，不支持中间 / 跨段通配或正则；通配匹配为 O(w) 线性遍历（w = 通配规则数，个位数，可忽略）。

---

*设计日期：2026-07-08*
*状态：待实现*
