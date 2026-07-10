# NSP Platform auth 全局杀开关（Kill Switch）设计

> 为 auth 中间件新增一个**全局认证开关**，用于紧急情况下**临时关闭入站 AK/SK 认证**。开关默认开启（认证生效）；业务方可在运行时将其关闭，使所有请求绕过签名校验直接放行。本设计刻意保持极简：不引入 config 依赖、不内置管理 API、不做 TTL 自动恢复——auth 包只提供"开关"这一能力对象，由业务方自行决定如何触发。

## 背景

NSP Platform 的 `auth` 包提供基于 AK/SK（HMAC-SHA256）的请求签名认证，通过 Gin 中间件 `AKSKAuthMiddleware` 挂载。正常情况下每个请求都必须通过签名校验。但存在一类紧急运维场景：例如凭证存储故障、签名库被误改、上游调用方签名逻辑出 bug 导致大面积请求被拒——此时需要一种"立即把 auth 关掉、让业务先跑起来"的应急手段，且要求**无需重启、可逆、可审计**。

系统特点允许它做得很简单：内部系统、请求方个位数、auth 中间件本就已有按路径放行的 `Skipper` 机制可借鉴。

## 目标

- 提供一个**全局**认证开关，运行时可瞬时关闭/恢复入站认证。
- 关闭后请求**不再经过签名校验**（不调用 `Verifier.Verify`），直接放行。
- **无需重启、无需重建路由**——开关在中间件内部短路实现。
- 保持 auth 包对 config 来源**零依赖**：只暴露开关能力，由业务方触发。
- 完全**向后兼容**：不传开关时行为与现状一致。

## 非目标

- **不做** 按路径 / 按凭证粒度的关闭（粒度只有"全局开 / 全局关"）。按路径放行已由现有 `Skipper` 覆盖。
- **不做** TTL 自动恢复（开关不会自己从"关"变回"开"；自动恢复属于"触发"，交给业务）。
- **不内置** 管理 HTTP 端点（关闭 auth 的运维接口由业务层决定是否暴露、如何鉴权）。
- **不影响** saga 等模块的**出站签名**（`saga/executor.go` 的 `signRequestIfNeeded`）。本开关的作用域仅限入站认证中间件。
- **不注入** 任何占位 credential——关闭时 context 中**没有** credential（见下文「关闭时的 context 语义」）。

## 设计决策

| 决策项 | 选择 | 说明 |
|--------|------|------|
| 粒度 | 全局 | 一个开关管所有请求，非按路径/按凭证 |
| 作用域 | 仅入站 `Verify` | 不碰 saga 出站 `Sign`（参与者仍按 AK/SK 验签） |
| 关闭时 context | **不注入** credential | `CredentialFromGin` / `CredentialFromContext` 返回 `(nil, false)` |
| 默认状态 | `enabled = true` | 开关默认开（认证生效），仅用于"临时关" |
| 控制面 | 包不绑 config | auth 暴露 `Switch` 能力对象，业务在 `config.OnChange` / 管理 API / flag 里拨 |
| API 形态 | 独立 `Switch` 类型 | 经 `MiddlewareOption.AuthSwitch` 注入；不污染 `Verifier`（保持其无状态） |
| 中间件链 | **不新增**中间件 | 在现有 `AKSKAuthMiddleware` 闭包内最前加一段短路 |
| 短路顺序 | 开关 → Skipper → Verify | 从粗到细；开关与 Skipper 正交共存 |
| 可观测性 | 仅状态翻转时记日志 | `SetEnabled` 翻转时 warn/info 各一条；**每请求不记**（避免刷屏） |
| 线程安全 | `atomic.Bool` | 每请求读、业务并发写 |

## 关闭时的 context 语义（核心）

关闭 auth 时，中间件短路放行，**不调用** `Verify`，也**不往** `gin.Context`（key `nsp.auth.credential`）和 `request.Context()` 写任何 credential。下游通过 `CredentialFromGin(c)` / `CredentialFromContext(ctx)` 取到的均为 `(nil, false)`。

**为什么选"不注入"而非"注入匿名 credential"**：

- 关闭 auth 时客户端很可能本就没带认证信息，注入一个假身份会误导下游。
- 审计日志 / 权限判断若基于一个不真实的 credential，语义有误导风险。
- 与现有 `Skipper`（如 `/health` 放行）的行为**完全一致**——放行即不写 credential。

**对下游的实际影响**（已全仓扫描验证，安全）：

| 下游组件 | 是否读 context credential | 关闭后的影响 |
|---|---|---|
| `examples/internal/handler` 的 `Hello` / `User` | 是（读 `cred.Label`），防御式 `if ok` | 无 breakage，仅响应里 `client` / `requested_by` 字段为空 |
| `saga/executor.go` 出站签名 `signRequestIfNeeded` | **否**（用 `step.AuthAK` + 自己的 `credStore`） | **无影响**——且本就应独立工作 |
| trace / logger / ratelimit / lock | 否 | 无影响 |

**强制约束**：凡需要调用方身份的 handler / 业务代码，**必须防御式**取 credential（`if cred, ok := auth.CredentialFromGin(c); ok { ... }`），不得假设它一定存在。example 已是此范式。该约束将作为代码审查要点。

## 模块结构

新增一个文件，其余文件只做最小改动：

```text
auth/
  switch.go          ← 新增：Switch 类型（约 25 行，含翻转日志）
  middleware.go      ← 改：MiddlewareOption 加 AuthSwitch 字段；闭包最前加短路
  switch_test.go     ← 新增：Switch 单测（含 -race）
  auth_test.go       ← 加：中间件在开关关闭时的行为用例
```

## Switch 类型

```go
// auth/switch.go
package auth

import (
    "sync/atomic"

    "github.com/jinleili-zz/nsp-platform/logger"
)

// Switch 是 auth 中间件的全局认证开关，并发安全。
// 内部存 disabled：零值 false = 认证开（安全默认）。
// 紧急时业务调 SetEnabled(false) 临时关闭入站认证。
type Switch struct {
    disabled atomic.Bool // true = 认证关；零值 false = 认证开
}

// NewSwitch 创建一个认证开启的 Switch。
// 零值 &Switch{} 同样是"认证开"，故 NewSwitch 主要用于语义清晰。
func NewSwitch() *Switch {
    return &Switch{} // disabled 零值 = false = 认证开
}

// SetEnabled 设置开关状态：true=认证开，false=认证关。
// 状态发生翻转时记一条日志（开→关 warn，关→开 info），便于审计"开着没关"。
// 状态未变（重复设同一值）时不记日志。
func (s *Switch) SetEnabled(on bool) {
    nowDisabled := !on
    prevDisabled := s.disabled.Swap(nowDisabled)
    if prevDisabled == nowDisabled {
        return // 状态未变，不记日志
    }
    if on {
        logger.Info("auth re-enabled via kill switch")
    } else {
        logger.Warn("auth disabled via kill switch")
    }
}

// IsEnabled 返回当前是否开启认证。
func (s *Switch) IsEnabled() bool { return !s.disabled.Load() }
```

**说明**：

- 内部字段刻意用 `disabled`（而非 `enabled`），使 `atomic.Bool` 的**零值 `false` 即"认证开"**。这样即便业务误用 `&Switch{}` 或 `var sw Switch`，auth 仍是开的——避免"忘记 `NewSwitch()` 就静默关闭认证"的安全坑。
- `atomic.Bool`（Go 1.19+，本项目 go 1.25.6）保证每请求读与业务并发写安全，无需额外锁。
- 用 `Swap` 取得上一次值，仅在状态真正翻转时记日志——避免业务回调每次触发都刷屏。
- `SetEnabled` 无 request context 可用，故用包级 `logger.Warn` / `logger.Info`（不带 trace_id；翻转是进程级事件，不绑定某次请求）。
- 双重兜底：`AuthSwitch` 为 nil 时中间件不短路（认证开）；传了零值 `&Switch{}` 也认证开。只有业务**显式**调 `SetEnabled(false)` 才会关。

## 中间件改造与短路顺序

`MiddlewareOption` 新增一个字段：

```go
type MiddlewareOption struct {
    Skipper      func(c *gin.Context) bool
    OnAuthFailed func(c *gin.Context, err error)
    AuthSwitch   *Switch // nil = 始终认证（完全向后兼容）
}
```

中间件闭包最前面加一段短路（**不新增中间件，仅在现有闭包内加一段**）：

```go
func AKSKAuthMiddleware(verifier *Verifier, opt *MiddlewareOption) gin.HandlerFunc {
    return func(c *gin.Context) {
        // 1) 全局杀开关（最优先，最广）
        if opt != nil && opt.AuthSwitch != nil && !opt.AuthSwitch.IsEnabled() {
            c.Next() // 不调 Verify，不注入 credential
            return
        }
        // 2) 路径级 Skipper（原有，原样）
        if opt != nil && opt.Skipper != nil && opt.Skipper(c) {
            c.Next()
            return
        }
        // 3) 正常认证（原有，原样）
        cred, err := verifier.Verify(c.Request)
        ...
    }
}
```

**短路顺序**固定为 **开关 → Skipper → Verify**（从粗到细，最易读）。三者均走向 `c.Next()`，顺序不影响正确性。开关与 Skipper **正交共存**：关 auth 时 `/health` 照常放行；开 auth 时 `/health` 仍被 Skipper 豁免。

**为什么不单独再 `r.Use` 一个 KillSwitch 中间件**：那样会真正多一个中间件（多一次链上跳转），且"auth 该不该关"本就是 auth 的职责，塞到 auth 前面一个独立中间件里属于职责拆错地方。故选"内部短路"。

## 业务接入示例

`examples/server` 走**静态演示**（与 ratelimit 一致，不接 config 包），在 main 里构造并演示：

```go
authSwitch := auth.NewSwitch() // 默认开
r.Use(auth.AKSKAuthMiddleware(verifier, &auth.MiddlewareOption{
    Skipper:    auth.NewSkipperByPath("/health"),
    AuthSwitch: authSwitch,
}))
// 演示：可用 flag/env 临时拨，例如 if *dev { authSwitch.SetEnabled(false) }
```

真实业务接 config 时，在 `loader.OnChange` 回调里拨（参照 `examples/config-example` 范式），auth 包不感知 config 来源：

```go
loader.OnChange(func(apply func(any) error) {
    var newCfg AppConfig
    if err := apply(&newCfg); err != nil {
        return
    }
    authSwitch.SetEnabled(!newCfg.Auth.Disabled) // 业务自定义配置项
})
```

## 错误处理

- `Switch` 无 error 返回路径：`SetEnabled` / `IsEnabled` 不会失败。
- 中间件：开关关闭分支仅 `c.Next()`，无 error。
- 默认兜底：`AuthSwitch` 为 nil 或 `NewSwitch()` 默认值均为"认证开"，接线遗漏不会意外关闭 auth。

## 测试策略

**`switch_test.go`**：

- `NewSwitch()` 默认 `IsEnabled() == true`。
- `SetEnabled(false)` → `IsEnabled() == false`；再 `SetEnabled(true)` → `true`。
- 重复设同一值不触发日志（用 logger 测试钩子或通过行为观察；若验证成本高则靠代码审查）。
- `-race`：并发 `SetEnabled` + `IsEnabled` 安全。

**`auth_test.go` 新增中间件用例**（`httptest`）：

- `AuthSwitch == nil` → 行为与现状完全一致（向后兼容，**现有用例不变**）。
- 开关**关**：无 auth 头的请求也返回 200（不 400 / 401）；下游 handler 中 `CredentialFromGin(c)` 为 `(nil, false)`。
- 开关**关**：无 auth 头（或签名非法）的请求也返回 200——若 `Verify` 被调用则这类请求**必被拒**（对照"开关开时同类请求 400"），返回 200 即证明短路生效、`Verify` 未执行。
- 开关从**关 → 开**后：无 auth 头的请求重新被拒（400）。
- **优先级**：开关关时，无论 Skipper 如何配置都放行（覆盖性）。

不依赖 PostgreSQL / Redis；纯内存，`go test ./auth -race` 即可。

## 依赖

- 核心仅用 Go 标准库 `sync/atomic`。
- `Switch.SetEnabled` 复用项目已有 `github.com/jinleili-zz/nsp-platform/logger`——**auth 包因此新增对 logger 的直接依赖**（与 ratelimit 包的做法一致）。这是"翻转即记日志"带来的唯一新依赖，可接受。
- 不引入新的第三方依赖。

## 限制

- 关闭 auth 后，context 中无 credential；依赖身份的下游 handler 必须防御式取（见「关闭时的 context 语义」）。
- 开关状态保存在进程内存中，**不跨实例共享**：多实例部署时需逐实例关闭（或由业务通过统一的 config / 配置中心广播）。这与 `MemoryNonceStore` 的单实例语义一致。
- 关闭期间不记每请求日志，仅记翻转事件——若需逐请求审计，可由业务在网关 / 反向代理层补 `X-NSP-Auth-Disabled` 之类响应头（本设计不强制）。
- 不做 TTL 自动恢复：一旦关闭，需业务方显式调 `SetEnabled(true)` 恢复。

---

*设计日期：2026-07-10*
*状态：待实现*
