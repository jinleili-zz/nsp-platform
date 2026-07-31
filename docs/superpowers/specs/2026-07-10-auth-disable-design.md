# NSP Platform auth 全局杀开关（Kill Switch）设计

> 为 auth 中间件新增一个**进程内全局认证开关**，用于紧急情况下**临时关闭入站 AK/SK 认证**。开关默认开启（认证生效）；业务方可在运行时将其关闭，使所有请求绕过签名校验直接放行。本设计刻意保持极简：不引入 config 依赖、不内置管理 API、不做 TTL 自动恢复、**auth 包不新增任何依赖**——只提供"开关 + 翻转观察者"这一能力对象，由业务方自行决定如何触发与审计。

## 背景

NSP Platform 的 `auth` 包提供基于 AK/SK（HMAC-SHA256）的请求签名认证，通过 Gin 中间件 `AKSKAuthMiddleware` 挂载。正常情况下每个请求都必须通过签名校验。但存在一类紧急运维场景：例如凭证存储故障、签名库被误改、上游调用方签名逻辑出 bug 导致大面积请求被拒——此时需要一种"立即把 auth 关掉、让业务先跑起来"的应急手段，且要求**无需重启、可逆、可审计**。

系统特点允许它做得很简单：内部系统、请求方个位数、auth 中间件本就已有按路径放行的 `Skipper` 机制可借鉴。

## 目标

- 提供一个**进程内全局**认证开关（同一 `Switch` 实例作用范围内），运行时可瞬时关闭/恢复入站认证。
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
- **不内置** 翻转日志——auth 不依赖 logger；审计由业务经 `OnChange` 观察者自行记录（见「Switch 类型」）。

## 设计决策

| 决策项 | 选择 | 说明 |
|--------|------|------|
| 粒度 | 进程内全局 | 同一 `Switch` 实例作用的所有请求；**跨实例不自动同步**（多实例需业务广播，见「限制」） |
| 作用域 | 仅入站 `Verify` | 不碰 saga 出站 `Sign`（参与者仍按 AK/SK 验签） |
| 关闭时 context | **不注入** credential | `CredentialFromGin` / `CredentialFromContext` 返回 `(nil, false)` |
| 默认状态 | `enabled = true` | 开关默认开（认证生效），仅用于"临时关" |
| 控制面 | 包不绑 config | auth 暴露 `Switch` 能力对象，业务在 `config.OnChange` / 管理 API / flag 里拨 |
| API 形态 | 独立 `Switch` 类型 | 经 `MiddlewareOption.AuthSwitch` 注入；不污染 `Verifier`（保持其无状态） |
| 中间件链 | **不新增**中间件 | 在现有 `AKSKAuthMiddleware` 闭包内最前加一段短路 |
| 短路顺序 | 开关 → Skipper → Verify | 从粗到细；**开关关闭时 Skipper 不执行**（见「中间件改造」） |
| 可观测性 | 翻转通知观察者（不内置日志） | `SetEnabled` 真正翻转时回调 `OnChange` 观察者；auth **不依赖 logger**，审计内容由业务决定 |
| 线程安全 | `atomic.Bool` + 两把锁 | 每请求读走 atomic（热路径无锁）；`RWMutex` 仅护 `onFlip` 切片（OnChange 注册），独立 `Mutex` 串行化「翻转 + 派发」保证审计顺序（见「Switch 类型」） |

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
  switch.go          ← 新增：Switch 类型 + OnChange 观察者（约 45 行，不依赖 logger）
  middleware.go      ← 改：MiddlewareOption 加 AuthSwitch 字段；闭包最前加短路
  switch_test.go     ← 新增：Switch 单测（含 -race）
  auth_test.go       ← 加：中间件在开关关闭时的行为用例
```

## Switch 类型

```go
// auth/switch.go
package auth

import (
    "sync"
    "sync/atomic"
)

// Switch 是 auth 中间件的进程内认证开关，并发安全。
// 内部存 disabled：零值 false = 认证开（安全默认）。
// 紧急时业务调 SetEnabled(false) 临时关闭入站认证。
type Switch struct {
    disabled atomic.Bool // true = 认证关；零值 false = 认证开

    mu     sync.RWMutex // 仅护 onFlip 切片（OnChange 注册时）
    onFlip []func(old, new bool) // 状态翻转观察者，由业务注册用于自记审计

    // flipMu 串行化「改状态 + 派发回调」整个翻转过程，保证审计顺序与真实状态一致。
    // 详见 SetEnabled 的并发说明。
    flipMu sync.Mutex
}

// NewSwitch 创建一个认证开启的 Switch。
// 零值 &Switch{} 同样是"认证开"，故 NewSwitch 主要用于语义清晰。
func NewSwitch() *Switch {
    return &Switch{} // disabled 零值 = false = 认证开
}

// OnChange 注册一个状态翻转观察者：开关从 old 翻到 new 时被调用。
// 可注册多个，按注册顺序调用。nil 回调被忽略。
//
// 用于业务在翻转时自行记录审计——操作者 / 来源 / 原因等只有业务层知道，
// auth 包不替它决定记什么，故 auth 不依赖 logger。
// 可在任意时刻调用（内部加 mu 写锁护切片）；通常在服务启动阶段注册。
func (s *Switch) OnChange(fn func(old, new bool)) {
    if fn == nil {
        return
    }
    s.mu.Lock()
    defer s.mu.Unlock()
    s.onFlip = append(s.onFlip, fn)
}

// SetEnabled 设置开关状态：true=认证开，false=认证关。
// 返回值表示本次调用是否真正造成状态翻转（重复设同一值返回 false 且不通知）。
// 真正翻转时，所有 OnChange 观察者按注册顺序被依次调用。
//
// 并发与审计顺序：flipMu 把「Swap 改状态 + 派发回调」整体串行化。
// 即便两个 goroutine 并发翻转，或调用方在管理 API 与 config 回调两侧同时拨开关，
// 每次翻转的回调块也不会交错——观察者看到的 (old,new) 序列与真实状态翻转顺序严格一致，
// 审计记录因此可靠。
//
// 禁止重入：OnChange 回调内不得再次调用本 Switch 的 SetEnabled（flipMu 不可重入，会自死锁）。
// 若需在翻转后联动其他状态，应在调用方（管理 API / config 回调）完成，而非在全局观察者
// 回调里反向改开关——后者会让"谁触发"的因果链难以审计。
//
// SetEnabled 本就是极低频运维操作，串行化无热路径代价（每请求 IsEnabled 仍走 atomic）。
func (s *Switch) SetEnabled(on bool) bool {
    s.flipMu.Lock()
    defer s.flipMu.Unlock()

    nowDisabled := !on
    prevDisabled := s.disabled.Swap(nowDisabled)
    if prevDisabled == nowDisabled {
        return false // 状态未变，不通知
    }
    old := !prevDisabled

    // 快照观察者：mu 只护切片，与 flipMu 不构成锁环。
    s.mu.RLock()
    cbs := append([]func(bool, bool){}, s.onFlip...)
    s.mu.RUnlock()

    // 持 flipMu 期间串行派发——本轮回调不会被并发翻转的下一轮打断。
    for _, cb := range cbs {
        cb(old, on)
    }
    return true
}

// IsEnabled 返回当前是否开启认证。
func (s *Switch) IsEnabled() bool { return !s.disabled.Load() }
```

**说明**：

- 内部字段刻意用 `disabled`（而非 `enabled`），使 `atomic.Bool` 的**零值 `false` 即"认证开"**。这样即便业务误用 `&Switch{}` 或 `var sw Switch`，auth 仍是开的——避免"忘记 `NewSwitch()` 就静默关闭认证"的安全坑。
- `atomic.Bool`（Go 1.19+，本项目 go 1.25.6）保证每请求读与业务并发写安全。
- `IsEnabled` 走 atomic 读，**热路径无锁**；`sync.RWMutex` 仅护 `onFlip` 切片（仅在 `OnChange` 注册与 `SetEnabled` 快照时触及，极低频）。
- 用 `Swap` 取得上一次值，仅在状态真正翻转时通知观察者并返回 `true`（重复设同一值返回 `false`、不通知）——既避免业务回调每次触发都刷屏，也让调用方能可靠判断"是不是我触发了这次翻转"，供其自行审计。
- **审计顺序保证**：`flipMu`（独立 `Mutex`）把「Swap 改状态 + 派发回调」整体串行化。即便两个 goroutine 并发翻转、或调用方在管理 API 与 config 回调两侧同时拨开关，每次翻转的回调块也不会交错，观察者看到的 `(old,new)` 序列与真实状态翻转顺序严格一致。代价仅是 `SetEnabled` 串行——它本就是极低频运维操作，热路径（每请求 `IsEnabled`）仍走 atomic。**对应的取舍**：为此**禁止回调内重入**调用 `SetEnabled`（`flipMu` 不可重入会自死锁）；联动其他状态应在调用方完成，而非在观察者回调里反向改开关。
- **审计由业务负责**：`OnChange` 观察者由业务注册，翻转时拿到 `(old, new)` 自行记录。操作者 / 来源 / 原因等只有业务层知道，auth 包不假定——故 **auth 不依赖 logger**（原稿曾内置 `logger.Warn` / `logger.Info`，评审后移除）。auth 也**不接收/透传业务 context / trace**：调用方最清楚"我是谁、为什么拨"，配合 `SetEnabled` 的返回值自行记录即可，无需把业务概念反向渗进 auth 包。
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

**短路顺序**固定为 **开关 → Skipper → Verify**（从粗到细，最易读）。

**开关与 Skipper 的关系**（非"正交"）：开关关闭时代码直接 `c.Next()` 返回，**`Skipper` 不会执行**。这无功能影响——auth 关 = 一切放行，Skipper 的判定本就无意义；关 auth 时 `/health` 照样放行，开 auth 时 `/health` 仍被 Skipper 豁免。**注意**：`Skipper` 按契约应为**纯判定**（现有 `NewSkipperByPath` 即是纯路径匹配），勿在其中放副作用（metrics / 注入头 / 限流标记），否则 auth 关闭时这些副作用会丢失。

**为什么不单独再 `r.Use` 一个 KillSwitch 中间件**：那样会真正多一个中间件（多一次链上跳转），且"auth 该不该关"本就是 auth 的职责，塞到 auth 前面一个独立中间件里属于职责拆错地方。故选"内部短路"。

## 业务接入示例

`examples/server` 走**静态演示**（与 ratelimit 一致，不接 config 包），在 main 里构造并演示：

```go
// 所有中间件应共享同一个 authSwitch 实例（进程内全局语义由此保证）
authSwitch := auth.NewSwitch() // 默认开

// 业务自记审计：状态翻转时由业务决定记什么（auth 包不替它记）。
authSwitch.OnChange(func(old, new bool) {
    if new {
        logger.Info("auth re-enabled")
    } else {
        logger.Warn("auth disabled via kill switch", "source", "example")
    }
})

r.Use(auth.AKSKAuthMiddleware(verifier, &auth.MiddlewareOption{
    Skipper:    auth.NewSkipperByPath("/health"),
    AuthSwitch: authSwitch,
}))
```

真实业务接 config 时，在 `loader.OnChange` 回调里拨，auth 包不感知 config 来源。**关键陷阱**：`config.Loader.OnChange` 仅在配置文件**变更**时触发，**不会回放首次 `Load` 的结果**（见 `config/viper.go`：`Load` 不触达回调、`OnChange` 仅 append 进切片、`executeCallbacks` 只由 fsnotify 文件事件驱动）。因此注册回调**之前**，必须先用首次加载的配置显式拨一次开关——否则进程以 `Auth.Disabled=true` 启动、或在紧急关闭 auth 期间重启时，`authSwitch` 会停留在默认「开」，造成**配置说关、实际开**的状态不一致（这正咬在本设计"紧急关闭"的核心场景上，属安全隐患，不可漏）：

```go
// 1) 首次加载的配置必须显式应用一次（OnChange 不会回放首次 Load）
var cfg AppConfig
if err := loader.Load(&cfg); err != nil {
    return err
}
authSwitch.SetEnabled(!cfg.Auth.Disabled) // 应用初始状态

// 2) 后续文件变更经 OnChange 热更新
loader.OnChange(func(apply func(any) error) {
    var newCfg AppConfig
    if err := apply(&newCfg); err != nil {
        return
    }
    // 返回值 = true 表示本次真正翻转；调用方可据此自行审计"是我触发的"
    authSwitch.SetEnabled(!newCfg.Auth.Disabled)
})
```

> 不照搬 `examples/config-example`「先 Load 打印、再 OnChange」的顺序：该示例只为演示热更新，不承担"初始状态必须落到开关上"的约束。

若需用 flag/env 触发，务必用**独立、命名明确**的开关（如 `--disable-auth`）并加醒目警告：仅用于紧急故障恢复，**不得在常规环境常开**；不要和 `--dev` 等业务开发 flag 绑定，以免误关生产 auth。

## 错误处理

- `Switch` 无 error 返回路径：`SetEnabled`（返回 bool 表示是否翻转，非错误）/ `IsEnabled` / `OnChange` 不会失败。
- 中间件：开关关闭分支仅 `c.Next()`，无 error。
- 默认兜底：`AuthSwitch` 为 nil 或 `NewSwitch()` 默认值均为"认证开"，接线遗漏不会意外关闭 auth。

## 测试策略

**`switch_test.go`**：

- `NewSwitch()` 默认 `IsEnabled() == true`；零值 `&Switch{}` 也 `== true`。
- `SetEnabled(false)` → `IsEnabled() == false`；再 `SetEnabled(true)` → `true`。
- 重复设同一值**不触发** `OnChange` 且 `SetEnabled` 返回 `false`；真正翻转时返回 `true`（用会翻转标志位的回调 + 检查返回值来验证）。
- `OnChange`：注册回调后，`SetEnabled` 真正翻转时回调以正确的 `(old, new)` 被调用；注册多个时按注册顺序调用；`nil` 回调被忽略。
- `-race`：并发 `SetEnabled` + `IsEnabled` + `OnChange` 安全；并发翻转时回调不交错（`flipMu` 串行化）。

**`auth_test.go` 新增中间件用例**（`httptest`）：

- `AuthSwitch == nil` → 行为与现状完全一致（向后兼容，**现有用例不变**）。
- 开关**关**：无 auth 头的请求也返回 200（不 400 / 401）；下游 handler 中 `CredentialFromGin(c)` 为 `(nil, false)`。
- 开关**关**：无 auth 头（或签名非法）的请求也返回 200——若 `Verify` 被调用则这类请求**必被拒**（对照"开关开时同类请求 400"），返回 200 即证明短路生效、`Verify` 未执行。
- 开关从**关 → 开**后：无 auth 头的请求重新被拒（400）。
- **优先级 + 副作用契约**：开关关时，用一个会自增计数器（或一调用即 `t.Fatal`）的 Skipper，断言它在认证关闭的请求路径上**被调用次数为 0**。仅断言"请求被放行"不足以区分"短路放行"与"先跑 Skipper 再放行"两种实现——而设计明确承诺关闭时不执行 Skipper（其副作用会消失，见「中间件改造」），该契约必须被直接验证，而非靠最终状态码间接推断。

不依赖 PostgreSQL / Redis；纯内存，`go test ./auth -race` 即可。

## 依赖

- 仅用 Go 标准库 `sync` / `sync/atomic`。
- **auth 包不新增任何依赖**（原稿曾让 `Switch` 内置 `logger` 调用，评审后改为 `OnChange` 观察者，审计交业务；auth 保持对 logger / config 等的零依赖）。
- 不引入新的第三方依赖。

## 安全影响

杀开关是安全敏感操作，关闭期间存在以下已知风险（本设计**不消除，仅披露**）：

- **重放窗口扩大**：`Verify` 同时负责消费 nonce（`aksk.go` 的 `Nonces.CheckAndStore`）。关闭期间请求不经过 `Verify`，nonce 不入库；恢复认证后，攻击者在**时间戳容忍窗（默认 5 分钟）内**重放关闭期截获的合法请求，该 nonce 会被当作全新 nonce 接受 → 重放成功。
  - 窗口被时间戳校验卡死在容忍窗内（默认 5 分钟），**非无限期**。
  - 实操严重性**低于**"auth 关闭"本身——关 auth 意味着任何人可不认证调用，暴露面远大于重放。
  - **恢复后建议**：轮换相关 AK/SK 凭证、监控异常流量。
- **auth 关闭 = 完全无认证**：关闭期间任何请求（含未签名 / 伪造）均放行。应把关闭时长压到最短，并在网关层加补偿控制（如 IP 白名单）。

## 限制

- 关闭 auth 后，context 中无 credential；依赖身份的下游 handler 必须防御式取（见「关闭时的 context 语义」）。
- 开关状态保存在进程内存中，**不跨实例共享**：多实例部署时需逐实例关闭（或由业务通过统一的 config / 配置中心广播）。这与 `MemoryNonceStore` 的单实例语义一致。
- 翻转审计由业务经 `OnChange` 自行记录，auth 包不内置日志；若需逐请求审计，可由业务在网关 / 反向代理层补 `X-NSP-Auth-Disabled` 之类响应头（本设计不强制）。
- 不做 TTL 自动恢复：一旦关闭，需业务方显式调 `SetEnabled(true)` 恢复。

## 文档同步清单

依据 `AGENTS.md`「文档维护要求」，实现本设计时须同步更新（不得只改代码不改文档）：

- `docs/auth.md` / `docs/modules/auth.md`：新增导出类型 `Switch`、构造函数 `NewSwitch`、方法 `SetEnabled` / `IsEnabled` / `OnChange`；`MiddlewareOption` 新增 `AuthSwitch` 字段；中间件"开关关闭时短路"的新行为。
- `AGENTS.md`：若其中列有 auth 模块导出 API 清单，补上上述符号。
- 必要时补一段"紧急关闭 auth"的运维说明（接线方式 + 安全影响）。

---

*设计日期：2026-07-10*
*状态：待实现（v3：纳入二轮评审反馈——`SetEnabled` 用 `flipMu` 串行化翻转通知并禁止重入、`SetEnabled` 返回是否翻转供调用方审计、接入示例补"注册 OnChange 前先应用首次 Load 配置"、测试改用计数 Skipper 直接断言关闭时不调 Skipper。v2：移除 logger 依赖改用 OnChange、补安全影响与文档同步清单、修正 Skipper/全局措辞）*
