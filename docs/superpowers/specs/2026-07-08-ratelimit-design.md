# NSP Platform 单实例 API 限流设计（基于 golang.org/x/time/rate）

> 本设计取代 `2026-07-07-ratelimit-design.md`。旧版本采用「自行用标准库实现令牌桶 + 通配符路径匹配 + 限流日志采样 + 自定义响应回调」的完备方案；本次按「尽量简单」的要求重做：改用官方 `golang.org/x/time/rate`，并砍掉通配符、日志采样、自定义回调等非必要机制。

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
- 不做路径通配符匹配（仅精确匹配）。
- 不做限流日志采样（每次命中都记一条 warn）。

## 设计决策

| 决策项 | 选择 | 说明 |
|--------|------|------|
| 限流算法 | 令牌桶（`golang.org/x/time/rate`） | 官方实现，并发安全，允许突发，适合内部系统 |
| 路径匹配 | 精确匹配 | 直接靠 `map[path]` 查找实现，不引入通配符 |
| 速率单位 | 每秒 QPS | 与 `x/time/rate` 原生单位（tokens/sec）一致，无需换算 |
| 响应方式 | 固定 429 JSON | 与 `auth` 中间件错误风格一致 |
| 热更新 | `UpdateRules` 整体重建 | 校验全过才替换；新桶满额，令牌重置 |
| 自定义回调 | 不提供 | 不要 `OnLimited`、不要 `Skipper`，中间件签名只接收 `limiter` |
| 日志 | 每次命中记一条 warn | 命中频率本身很低，不做采样 |
| 并发模型 | `map + sync.RWMutex` | 读路径读锁护住 map 查找，`rate.Limiter` 自身并发安全 |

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
// Rule 定义一条精确路径的限流规则。
type Rule struct {
    Path  string // 精确匹配的请求路径，如 "/api/v1/expensive"，不能为空
    Rate  int    // 每秒允许的请求数（QPS），必须 > 0
    Burst int    // 瞬时突发上限，必须 > 0
}
```

`validateRules(rules []Rule) error` 逐条 + 整体校验，任一非法即返回 error：

- `Path` 经 `strings.TrimSpace` 后不能为空。
- `Rate > 0`。**必须严格大于 0**——`rate.Limit(0)` 在 `x/time/rate` 里有「不限流」的特殊语义，误传 0 会静默放开，必须在校验里挡住。
- `Burst > 0`（`rate.NewLimiter` 要求 burst ≥ 1，一致）。
- 同一批 `rules` 内 `Path` 不能重复。

**路径匹配**：精确匹配直接靠 `map[path]` 查找实现，不再需要单独的 `match` 函数——map 的 key 查找本身就是精确匹配。未命中任何规则的 path 不限流。

## Limiter 核心

```go
type Limiter struct {
    mu       sync.RWMutex
    limiters map[string]*rate.Limiter // key = Rule.Path
}
```

### `NewLimiter(rules []Rule) (*Limiter, error)`

1. 调 `validateRules`，任一非法则返回 error。
2. 全过后为每条规则建一个 `rate.NewLimiter(rate.Limit(r.Rate), r.Burst)`，装入 map。
3. 新桶初始即满（令牌数 = `Burst`），即启动时允许一次完整突发。

### `Allow(path string) bool`

1. `RLock`，从 `limiters[path]` 取出对应的 `*rate.Limiter` 指针，`RUnlock`。
2. 未命中（`ok == false`）→ 返回 `true`（不限流）。
3. 命中 → 调 `limiter.Allow()` 返回其结果。

读锁只护住「查 map」这一下，**不嵌套 `rate.Limiter` 自己的锁**：先取出指针释放读锁，再调 `Allow()`。

### `UpdateRules(rules []Rule) error`（热更新）

1. **离线校验**：先不上锁，调 `validateRules`。任一非法则直接返回 error，旧规则原样保留。
2. **构建新 map**：全过后，为每条新规则建一个新的 `*rate.Limiter`，组装成全新 map。
3. **原子替换**：`Lock` → 用新 map 整体替换 `limiters` 字段 → `Unlock`。

即「整体重建、令牌重置」：每次热更新后所有桶重新装满。考虑到改配置是低频运维操作，影响可忽略。

### 关键正确性点

- **原子性**：校验在加锁前完成，校验失败时旧 map 完好无损；替换只是给 `limiters` 字段重新赋值，瞬间完成。
- **热更新与在途请求**：替换瞬间，正在执行 `Allow` 的 goroutine 可能持有旧 limiter 的指针——这没问题，旧 limiter 在 GC 前仍可用，那次请求照常判定。
- **并发安全**：`rate.Limiter` 自身并发安全；`RWMutex` 只护 map 的读写。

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
    logger.FieldPath, path,
    logger.FieldMethod, c.Request.Method,
    logger.FieldClientIP, c.ClientIP(),
)
```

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

## 配置与示例接入

`examples/server` 当前不接 config 包，采用**静态接入**：硬编码几条规则，`NewLimiter` 后挂中间件演示 429 效果。

```go
limiter, err := ratelimit.NewLimiter([]ratelimit.Rule{
    {Path: "/api/v1/expensive", Rate: 5, Burst: 10},
    {Path: "/api/v1/batch",     Rate: 2, Burst: 5},
})
if err != nil {
    panic("failed to create rate limiter: " + err.Error())
}
// 顺序：Recovery → Trace → Logger → RateLimit → Auth
r.Use(ratelimit.GinMiddleware(limiter))
```

热更新的正确性由单元测试覆盖 `UpdateRules`。真实业务服务接入 config 时，自行在 `loader.OnChange` 回调里调 `limiter.UpdateRules(cfg.RateLimit.Rules)`（参照 `examples/config-example` 范式），限流包本身不绑定 config 来源。

## 错误处理

- `NewLimiter` 失败：示例中 `panic`；业务方可改为记日志 + 降级（如不挂限流中间件）。
- `UpdateRules` 失败：返回 error，**旧规则继续生效**，调用方记 error 日志即可。
- 中间件：无 error 返回路径，命中即 429。

## 测试策略

`ratelimit_test.go`：

- `validateRules`：空 path、`Rate <= 0`、`Burst <= 0`、重复 path、合法通过。
- `NewLimiter`：合法规则构造成功；非法规则返回 error。
- `Allow`：未命中 path 不限流（true）；命中后 burst 内放行、超限拒绝、`time.Sleep` 后随速率恢复。
- `UpdateRules`：合法替换生效（令牌重置为满，可立即放过 burst 个请求）；非法时旧规则保留（仍按旧规则限流）；`-race` 下并发 `Allow` + `UpdateRules` 安全。

`middleware_test.go`（`httptest`）：

- 未限流请求返回 200。
- 超限请求返回 429，body 为 `{"code":429,"message":"rate limit exceeded"}`。
- 被限流后 `c.Abort()` 生效：后续 handler 未执行（用一个会翻转标志位的 handler 验证标志位未变）。
- 不同 path 各自独立计数，互不干扰。

warn 日志的「每次命中都记」不强制单测（验证需 logger 测试钩子，增加复杂度），靠代码审查保证。

不依赖 PostgreSQL / Redis；纯内存，`go test ./ratelimit -race` 即可。

## 依赖

- 核心限流逻辑使用 `golang.org/x/time/rate`（**从 indirect 提升为直接依赖**）+ Go 标准库（`sync`、`net/http`、`strings` 等）。
- `GinMiddleware` 复用项目已有的 `github.com/gin-gonic/gin` 与 `github.com/jinleili-zz/nsp-platform/logger`，不引入新的第三方依赖。

## 限制

- 单实例限流：多实例部署时总限流配额会随实例数翻倍（N 个实例 = N 倍总通过量）。
- 限流状态保存在进程内存中，实例重启后重置。
- 热更新采用整体重建，更新瞬间令牌重置为满（低频运维操作，可接受）。

---

*设计日期：2026-07-08*
*状态：待实现*
