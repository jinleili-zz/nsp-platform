# NSP Platform AK/SK 按凭证限制 API 访问设计（AllowedPaths）

> 设计风格对齐 `2026-07-08-ratelimit-design.md`：极简实现、砍掉非必要机制、业务零改动接入。

## 背景

NSP Platform 的 auth 模块基于 AK/SK 做 HMAC-SHA256 签名认证。当前 `Credential` 只有 `AccessKey/SecretKey/Label/Enabled` 四个字段——认证通过即可访问**所有**接口。实际业务中不同调用方（如订单服务、报表客户端）只应访问各自领域的 API，需要按凭证限制可访问的 API 范围。

现状关键事实：

- `AKSKAuthMiddleware` 在 `verifier.Verify` 成功后已持有 `*Credential` 与请求的 path，是天然的授权检查点。
- saga 模块只用客户端 `Signer` 做出站签名，不做服务端验证，不受本设计影响。
- 内部平台、请求方个位数（同 ratelimit 设计的前提），简单方案足够。

## 目标

- 不同 AK/SK 对只能访问配置允许的**路径前缀**。
- **空 `AllowedPaths` = 允许全部**：现有业务零改动、行为不变。
- 权限跟凭证走，一处配置；`MemoryStore.Add` 天然支持热更新。
- 错误响应风格与 auth 现有 JSON 格式一致（对齐 ratelimit 的 429 范式）。

## 非目标

- 不做 method 维度控制。
- 不做拒绝列表（deny-list）。
- 不做通配符/正则路径匹配（按路径段前缀）。
- 不改动 `Verifier.Verify()`（保持纯签名验证职责）与 saga 客户端签名链路。
- 不新增独立的授权中间件/授权存储（authn 与 authz 同在 auth 中间件内处理）。

## 设计决策

| 决策项 | 选择 | 说明 |
|--------|------|------|
| 权限载体 | `Credential.AllowedPaths` 字段 | 权限跟凭证走，一处配置；自定义 `CredentialStore`（DB 实现）加一列即可支持 |
| 匹配方式 | 按路径段的前缀匹配 | `/api/v1/orders` 匹配自身与 `/api/v1/orders/123`，不匹配 `/api/v1/orders2`；避免裸 `HasPrefix` 误匹配 |
| 默认策略 | 空 = 允许全部 | 向后兼容；限制是逐凭证显式开启 |
| 检查点 | `AKSKAuthMiddleware` 内、签名验证成功后 | 复用现有失败处理路径（`OnAuthFailed` / 默认 handler） |
| 拒绝响应 | 403 JSON | 认证已通过、无权访问，符合 HTTP 语义（401 留给认证失败） |
| 错误暴露 | 哨兵错误 `ErrAccessDenied` | 可 `errors.Is` 判断；映射 403 |
| 热更新 | `MemoryStore.Add` 整体覆盖凭证 | 已有能力，不新增机制 |
| method 维度 | 不支持 | 已确认前缀即可覆盖场景 |

**安全说明**：授权判定基于的 path 参与客户端 HMAC 签名（StringToSign 第 2 行 Canonical URI），请求途中篡改路径会导致签名校验失败，因此授权不可通过改写路径绕过。

## 数据模型

`auth/store.go` 的 `Credential` 新增一个字段：

```go
// AllowedPaths lists the path prefixes this credential may access.
// Empty or nil means all paths are allowed (backward compatible).
AllowedPaths []string
```

加字段不破坏任何现有代码（具名 struct literal），空值不改变行为。

## 路径匹配规则

新增内部函数（`middleware.go`）：

```go
// pathAllowed reports whether path is permitted by the allowed prefixes.
// Empty allowed means all paths are permitted. Empty entries are ignored.
func pathAllowed(allowed []string, path string) bool

// matchPathPrefix reports whether path falls under prefix (segment-aware).
func matchPathPrefix(prefix, path string) bool
```

匹配语义：`prefix` trim 后为空 → 忽略该条目；否则：

- `path == prefix` → 命中；
- `path` 更长且 `strings.HasPrefix(path, prefix)` 时，仅当 **prefix 以 `/` 结尾**或 **path 中 prefix 之后紧跟的字符是 `/`** → 命中；
- 其余不命中。

效果示例：

| AllowedPaths 条目 | `/api/v1/orders` | `/api/v1/orders/123` | `/api/v1/orders2` | `/api/v1/payments` |
|---|---|---|---|---|
| `/api/v1/orders` | ✅ | ✅ | ❌ | ❌ |
| `/api/v1/` | ✅ | ✅ | ✅ | ✅ |
| `""`（空条目） | ❌ | ❌ | ❌ | ❌ |
| 未配置（nil/空列表） | ✅ | ✅ | ✅ | ✅ |

查询串（query）不参与匹配，仅判定 `c.Request.URL.Path`。

## 中间件行为

`AKSKAuthMiddleware` 的流程从两步变三步：

```
1. Skipper 豁免检查（不变；豁免同时豁免授权）
2. verifier.Verify(c.Request)           ← 签名验证（不变）
3. pathAllowed(cred.AllowedPaths, path) ← 新增：未命中走失败路径
```

失败路径完全复用现状：优先 `opt.OnAuthFailed(c, err)`，否则默认 handler。即授权失败与认证失败共享同一套自定义处理入口。

## 错误处理

- 新增哨兵错误（`aksk.go`，与其他哨兵错误放一起）：

```go
// ErrAccessDenied is returned when the credential is not allowed
// to access the requested path.
ErrAccessDenied = errors.New("requested path is not allowed")
```

- `ErrorToHTTPStatus` 新增分支：`errors.Is(err, ErrAccessDenied) → http.StatusForbidden`。
- 默认响应体（对齐现有 `c.JSON(status, gin.H{"code","message"})` 风格）：

```go
c.JSON(http.StatusForbidden, gin.H{
    "code":    http.StatusForbidden,
    "message": "requested path is not allowed",
})
```

## 配置与示例接入

服务端接入方式完全不变；需要限制的凭证多写一行。`examples/server/main.go` 静态接入演示（同 ratelimit 范式）：

```go
credStore := auth.NewMemoryStore([]*auth.Credential{
    {
        AccessKey: "test-ak",
        SecretKey: "test-sk-1234567890abcdef",
        Label:     "test-client",
        Enabled:   true,
        // 不配置 AllowedPaths → 允许全部（演示向后兼容）
    },
    {
        AccessKey:    "demo-ak",
        SecretKey:    "demo-sk-abcdef1234567890",
        Label:        "demo-client",
        Enabled:      true,
        AllowedPaths: []string{"/api/v1/orders"}, // 只允许订单前缀
    },
})
```

热更新：`MemoryStore.Add(cred)` 按 AK 整体覆盖（含 `AllowedPaths`）。真实业务服务接入 config 时，在 `loader.OnChange` 回调里更新 store 即可，auth 包本身不绑定配置来源。

## 测试策略

纯内存，`go test ./auth -race`，不依赖 PostgreSQL / Redis。

- `pathAllowed` / `matchPathPrefix` 单测：表驱动覆盖上表全部边界（空列表放行、空条目忽略、尾斜杠前缀、段边界不误匹配）。
- 中间件测试（httptest，复用 `setupTestVerifier` / `createTestRequest` 模式）：
  - 签名有效 + `AllowedPaths` 为空 → 任意路径 200（回归兼容）；
  - 命中前缀 → 200；未命中 → 403，body 为 `{"code":403,"message":"requested path is not allowed"}`；
  - 403 时 `c.Abort()` 生效（后续 handler 不执行，用标志位 handler 验证）；
  - `OnAuthFailed` 收到的 err 满足 `errors.Is(err, ErrAccessDenied)`。
- `TestErrorToHTTPStatus` 补充 `ErrAccessDenied → 403` 断言。
- 现有全部测试保持通过（向后兼容验证）。

## 依赖

零新增依赖：仅 Go 标准库（`strings` 已引入）。

## 兼容性影响面

| 使用方 | 影响 |
|---|---|
| `examples/server`（服务端中间件） | 无（可选加演示配置） |
| saga `Signer` 出站签名（客户端） | 无 |
| saga `CredentialStore.GetByAK` 读 AK/SK | 无（只读 AccessKey/SecretKey） |
| 自定义 `CredentialStore` 实现 | 无（空 `AllowedPaths` 行为不变；需要限制时自行加列） |

## 限制

- 仅路径前缀授权，不含 method、query、header 维度。
- 授权规则随凭证整体生效，无独立的热更新通道（跟随凭证存储的更新节奏）。
- Skipper 豁免的路径同时豁免授权（与现状一致）。

---

*设计日期：2026-10-13*
*状态：待实现*
