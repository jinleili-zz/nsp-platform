---
name: nsp-use-auth
description: 使用 nsp-platform 的 auth 模块（github.com/jinleili-zz/nsp-platform/auth）。当需要服务间 AK/SK HMAC-SHA256 签名认证、防篡改防重放、Gin AKSK 中间件、签发/校验请求时使用。覆盖 Signer/Verifier、CredentialStore、NonceStore（含生产环境 Redis 实现）、AKSKAuthMiddleware、错误到 HTTP 状态映射。
metadata:
  author: nsp-platform
  version: "1.0"
---

# 使用 auth 模块

服务间 AK/SK 签名认证（`NSP-HMAC-SHA256`），防篡改 + Nonce 防重放 + 时间戳防过期。import：`github.com/jinleili-zz/nsp-platform/auth`。

## 何时用 / 不用

- **用**：服务间互调的身份校验（机器到机器）；需要防篡改、防重放。
- **不用**：面向终端用户的登录态（用 JWT/Session/OAuth）；公开匿名接口（用 skipper 放行）。

## 核心 API（以代码为准）

**凭证模型**
- `Credential{ AccessKey, SecretKey, Label, Enabled }`
- `CredentialStore` interface、`NewMemoryStore([]*Credential)`
- `CredentialFromGin(c) (*Credential, bool)`、`CredentialFromContext(ctx)`、`ContextWithCredential(ctx, cred)`

**Nonce 防重放**
- `NonceStore` interface、`NewMemoryNonceStore()`（**仅单实例可用，见坑**）

**签发 / 校验**
- `NewSigner(ak, sk string) *Signer`：客户端侧签发请求。
- `NewVerifier(store CredentialStore, nonces NonceStore, cfg *VerifierConfig) *Verifier`：服务端侧校验。

**Gin 中间件**
- `AKSKAuthMiddleware(verifier *Verifier, opt *MiddlewareOption) gin.HandlerFunc`
- `MiddlewareOption`；跳过：`NewSkipperByPath(paths...)`、`NewSkipperByPathPrefix(prefixes...)`（如放行 `/health`）

**错误 → HTTP 状态**
- `ErrorToHTTPStatus(err) int`（= `HTTPStatusFromError`）：把 `ErrXxx` 映射到 401/403/408/413 等。

**关键常量**
- `AuthScheme = "NSP-HMAC-SHA256"`
- Header：`HeaderAuthorization="Authorization"`、`HeaderNonce="X-NSP-Nonce"`、`HeaderTimestamp="X-NSP-Timestamp"`、`HeaderSignedHeaders="X-NSP-SignedHeaders"`
- `DefaultNonceTTL = 15 * time.Minute`、`DefaultTimestampTolerance = 5 * time.Minute`、`DefaultSignedHeaders = "content-type;x-nsp-nonce;x-nsp-timestamp"`、`MaxRequestBodySize = 10MB`

**错误变量**：`ErrMissingAuthHeader`、`ErrInvalidAuthFormat`、`ErrMissingTimestamp`、`ErrMissingNonce`、`ErrTimestampExpired`、`ErrNonceReused`、`ErrAKNotFound`、`ErrSignatureMismatch`、`ErrBodyTooLarge`。

## 标准接法

**服务端（Gin 中间件）**
```go
credStore := auth.NewMemoryStore([]*auth.Credential{
    {AccessKey: "ak", SecretKey: "sk", Label: "client-a", Enabled: true},
})
nonceStore := auth.NewMemoryNonceStore()
defer nonceStore.Stop()
verifier := auth.NewVerifier(credStore, nonceStore, nil)

r.Use(auth.AKSKAuthMiddleware(verifier, &auth.MiddlewareOption{
    Skipper: auth.NewSkipperByPath("/health"),
}))
// handler 内：cred, _ := auth.CredentialFromGin(c)
```

**客户端（签发）**
```go
signer := auth.NewSigner(ak, sk)
req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
if err := signer.Sign(req); err != nil {   // 注入签名 Header（计算并写入 Authorization 等）
    return err
}
resp, err := httpClient.Do(req)
```

## 生产环境必做：Redis NonceStore

`MemoryNonceStore` **不跨进程**，多实例部署下同一 Nonce 可在不同实例通过校验，防重放失效。**生产必须实现 Redis 版**（`SETNX` + TTL 原子保证全局唯一）：

```go
func (s *RedisNonceStore) CheckAndStore(ctx context.Context, nonce string, ttl time.Duration) (bool, error) {
    key := "nsp:nonce:" + nonce
    ok, err := s.rdb.SetNX(ctx, key, 1, ttl*2).Result()
    if err != nil { return false, err }
    return !ok, nil // true=已使用(重放)，false=新 nonce
}
```

## 常见坑

- **401 但签名看着对**：① 客户端/服务端时钟差 >5 分钟（查 NTP）；② Nonce 15 分钟内复用；③ `X-NSP-SignedHeaders` 里 Header 名必须小写；④ body 签名后被框架改写。
- **多实例防重放失效**：用了 `MemoryNonceStore`——切 Redis 版。
- **AK 存在却 401**：该 `Credential.Enabled = false`。
- **签名比较**：内部已用 `hmac.Equal`（防时序攻击）；自定义校验时勿用 `==` 比签名。

## 深入

权威文档 `docs/modules/auth.md`；可运行示例 `examples/server/`、`examples/testclient/`。选型与中间件链见 `nsp-platform` skill；排障见 `nsp-diagnose`。
