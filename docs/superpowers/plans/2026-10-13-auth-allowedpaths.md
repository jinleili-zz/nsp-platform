# Auth AllowedPaths 实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 为 auth 模块实现按 AK/SK 凭证限制可访问 API（路径前缀）的能力，空配置 = 允许全部，现有业务零改动。

**Architecture:** 在 `Credential` 上新增 `AllowedPaths []string` 字段（权限跟凭证走）；`AKSKAuthMiddleware` 在签名验证成功后调用内部函数 `pathAllowed` 做**按路径段的前缀匹配**，未命中走现有失败路径（`OnAuthFailed` / 默认 handler），返回 403 + 哨兵错误 `ErrAccessDenied`。`Verifier.Verify()` 保持纯签名验证职责不变。

**Tech Stack:** Go 标准库（`strings`、`net/http`、`errors`）+ 项目已有 Gin。零新增第三方依赖。

**规格文档:** `docs/superpowers/specs/2026-10-13-auth-allowedpaths-design.md`

**工作分支:** `feat/auth-allowedpaths`（已存在，基于 main，设计文档已提交）

---

## 文件结构

| 文件 | 动作 | 职责 |
|---|---|---|
| `auth/middleware.go` | 修改 | 新增 `pathAllowed`/`matchPathPrefix` 内部函数；中间件加授权检查；抽取 `handleAuthFailure` 复用失败路径 |
| `auth/aksk.go` | 修改 | 新增哨兵错误 `ErrAccessDenied`；`ErrorToHTTPStatus` 增加 403 映射 |
| `auth/store.go` | 修改 | `Credential` 新增 `AllowedPaths` 字段 |
| `auth/auth_test.go` | 修改 | 新增 `TestPathAllowed`、`TestAllowedPathsAuthorization`、`TestAllowedPathsOnAuthFailed`；扩展 `TestErrorToHTTPStatus` |
| `examples/server/main.go` | 修改 | demo-ak 凭证加 `AllowedPaths` 演示 |
| `docs/modules/auth.md` | 修改 | 补充 AllowedPaths 文档与错误码 |

**不改动：** `auth/nonce.go`、`auth/aksk.go` 的签名/验证逻辑、saga 模块（客户端 `Signer` 不受影响）。

---

### Task 1: 路径匹配纯函数（TDD）

**Files:**
- Modify: `auth/middleware.go`（文件末尾追加函数）
- Test: `auth/auth_test.go`（文件末尾追加测试）

- [x] **Step 1: 写失败测试**

在 `auth/auth_test.go` 文件末尾追加（import 块无需改动，本测试只用已有依赖）：

```go
// TestPathAllowed tests segment-aware path prefix matching for AllowedPaths.
func TestPathAllowed(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		path    string
		want    bool
	}{
		{"nil allowed allows all", nil, "/api/v1/orders", true},
		{"empty allowed allows all", []string{}, "/api/v1/anything", true},
		{"exact match", []string{"/api/v1/orders"}, "/api/v1/orders", true},
		{"sub-path match", []string{"/api/v1/orders"}, "/api/v1/orders/123", true},
		{"segment boundary not matched", []string{"/api/v1/orders"}, "/api/v1/orders2", false},
		{"sibling path not matched", []string{"/api/v1/orders"}, "/api/v1/payments", false},
		{"trailing slash prefix matches descendants", []string{"/api/v1/"}, "/api/v1/payments", true},
		{"prefix longer than path not matched", []string{"/api/v1/"}, "/api/v1", false},
		{"empty entry ignored", []string{""}, "/api/v1/orders", false},
		{"empty entry among valid ones", []string{"", "/api/v1/orders"}, "/api/v1/orders", true},
		{"root prefix allows all", []string{"/"}, "/api/v1/orders", true},
		{"second entry matches", []string{"/api/v1/payments", "/api/v1/orders"}, "/api/v1/orders/123", true},
		{"whitespace entry ignored", []string{"  "}, "/api/v1/orders", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pathAllowed(tt.allowed, tt.path); got != tt.want {
				t.Errorf("pathAllowed(%v, %q) = %v, want %v", tt.allowed, tt.path, got, tt.want)
			}
		})
	}
}
```

- [x] **Step 2: 运行测试确认失败**

Run: `go test ./auth -run TestPathAllowed -v`
Expected: 编译失败，`undefined: pathAllowed`

- [x] **Step 3: 写最小实现**

在 `auth/middleware.go` 文件末尾追加（`strings` 已在该文件 import）：

```go
// pathAllowed reports whether the request path is permitted by the
// credential's allowed path prefixes.
// An empty allowed list means all paths are permitted (backward compatible).
// Empty entries (after trimming whitespace) are ignored.
func pathAllowed(allowed []string, path string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, prefix := range allowed {
		if matchPathPrefix(prefix, path) {
			return true
		}
	}
	return false
}

// matchPathPrefix reports whether path falls under prefix using
// segment-aware matching: prefix matches path itself, or a longer path
// whose next character after prefix is "/". A prefix ending in "/"
// matches all descendants. This prevents "/api/v1/orders" from
// matching "/api/v1/orders2".
func matchPathPrefix(prefix, path string) bool {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return false
	}
	if path == prefix {
		return true
	}
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	// path is longer than prefix; require a segment boundary.
	if strings.HasSuffix(prefix, "/") {
		return true
	}
	return path[len(prefix)] == '/'
}
```

- [x] **Step 4: 运行测试确认通过**

Run: `go test ./auth -run TestPathAllowed -v`
Expected: PASS（13 个子测试全过）

- [x] **Step 5: 提交**

```bash
git add auth/middleware.go auth/auth_test.go
git commit -m "feat(auth): 新增按路径段的前缀匹配函数 pathAllowed

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 2: ErrAccessDenied 哨兵错误与 403 映射（TDD）

**Files:**
- Modify: `auth/aksk.go`（哨兵错误块约 58-85 行；`ErrorToHTTPStatus` 约在 464 行）
- Test: `auth/auth_test.go`（`TestErrorToHTTPStatus` 表约 503-525 行）

- [x] **Step 1: 扩展失败测试**

在 `auth/auth_test.go` 的 `TestErrorToHTTPStatus` 测试表中、`{ErrSignatureMismatch, http.StatusUnauthorized},` 之后、`{errors.New("unknown error"), http.StatusInternalServerError},` 之前插入一行：

```go
		{ErrAccessDenied, http.StatusForbidden},
```

- [x] **Step 2: 运行测试确认失败**

Run: `go test ./auth -run TestErrorToHTTPStatus -v`
Expected: 编译失败，`undefined: ErrAccessDenied`

- [x] **Step 3: 写最小实现**

3a. 在 `auth/aksk.go` 哨兵错误块中（`ErrBodyTooLarge` 定义之后）追加：

```go
	// ErrAccessDenied is returned when a valid credential is not allowed
	// to access the requested path (AllowedPaths restriction).
	ErrAccessDenied = errors.New("requested path is not allowed")
```

3b. 修改 `ErrorToHTTPStatus`：在 401 分支之后、`default` 之前新增 403 分支，并同步更新函数顶部的文档注释：

```go
// ErrorToHTTPStatus maps authentication errors to HTTP status codes.
// Returns:
//   - 400 Bad Request: ErrMissingAuthHeader, ErrInvalidAuthFormat, ErrMissingTimestamp, ErrMissingNonce
//   - 401 Unauthorized: ErrTimestampExpired, ErrNonceReused, ErrAKNotFound, ErrSignatureMismatch
//   - 403 Forbidden: ErrAccessDenied
//   - 500 Internal Server Error: all other errors
func ErrorToHTTPStatus(err error) int {
	switch {
	case errors.Is(err, ErrMissingAuthHeader),
		errors.Is(err, ErrInvalidAuthFormat),
		errors.Is(err, ErrMissingTimestamp),
		errors.Is(err, ErrMissingNonce):
		return http.StatusBadRequest

	case errors.Is(err, ErrTimestampExpired),
		errors.Is(err, ErrNonceReused),
		errors.Is(err, ErrAKNotFound),
		errors.Is(err, ErrSignatureMismatch):
		return http.StatusUnauthorized

	case errors.Is(err, ErrAccessDenied):
		return http.StatusForbidden

	default:
		return http.StatusInternalServerError
	}
}
```

- [x] **Step 4: 运行测试确认通过**

Run: `go test ./auth -run TestErrorToHTTPStatus -v`
Expected: PASS

- [x] **Step 5: 提交**

```bash
git add auth/aksk.go auth/auth_test.go
git commit -m "feat(auth): 新增 ErrAccessDenied 哨兵错误并映射 403

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 3: Credential.AllowedPaths 字段与中间件授权检查（TDD）

**Files:**
- Modify: `auth/store.go`（`Credential` 结构体约 12-21 行）
- Modify: `auth/middleware.go`（`AKSKAuthMiddleware` 约 31-62 行）
- Test: `auth/auth_test.go`（文件末尾追加）

- [x] **Step 1: 写失败测试**

在 `auth/auth_test.go` 文件末尾追加两个测试函数。注意：import 块需新增 `"strings"`（放在 `"strconv"` 与 `"testing"` 之间，保持字母序）；`errors` 已存在。

```go
// TestAllowedPathsAuthorization tests the per-credential path prefix
// access control in the Gin middleware.
func TestAllowedPathsAuthorization(t *testing.T) {
	gin.SetMode(gin.TestMode)

	restrictedCred := &Credential{
		AccessKey:    "restricted-ak-001",
		SecretKey:    "restricted-sk-secret-001",
		Label:        "restricted-service",
		Enabled:      true,
		AllowedPaths: []string{"/api/v1/orders"},
	}
	store := NewMemoryStore([]*Credential{testCred, restrictedCred})
	nonceStore := NewMemoryNonceStore()
	defer nonceStore.Stop()
	verifier := NewVerifier(store, nonceStore, nil)

	router := gin.New()
	router.Use(AKSKAuthMiddleware(verifier, nil))

	handlerCalled := false
	register := func(path string) {
		router.GET(path, func(c *gin.Context) {
			handlerCalled = true
			c.JSON(http.StatusOK, gin.H{"status": "ok"})
		})
	}
	register("/api/v1/orders")
	register("/api/v1/payments")

	doSignedGET := func(t *testing.T, ak, sk, path string) *httptest.ResponseRecorder {
		t.Helper()
		signer := NewSigner(ak, sk)
		req, err := http.NewRequest("GET", path, nil)
		if err != nil {
			t.Fatalf("Failed to create request: %v", err)
		}
		if err := signer.Sign(req); err != nil {
			t.Fatalf("Failed to sign request: %v", err)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// Empty AllowedPaths (testCred) must keep allowing every path.
	t.Run("EmptyAllowedPathsAllowsAll", func(t *testing.T) {
		handlerCalled = false
		w := doSignedGET(t, testCred.AccessKey, testCred.SecretKey, "/api/v1/payments")
		if w.Code != http.StatusOK {
			t.Errorf("Expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if !handlerCalled {
			t.Error("Expected handler to be called")
		}
	})

	t.Run("AllowedPrefixHit", func(t *testing.T) {
		handlerCalled = false
		w := doSignedGET(t, restrictedCred.AccessKey, restrictedCred.SecretKey, "/api/v1/orders")
		if w.Code != http.StatusOK {
			t.Errorf("Expected status 200, got %d: %s", w.Code, w.Body.String())
		}
		if !handlerCalled {
			t.Error("Expected handler to be called")
		}
	})

	t.Run("AllowedPrefixMissReturns403", func(t *testing.T) {
		handlerCalled = false
		w := doSignedGET(t, restrictedCred.AccessKey, restrictedCred.SecretKey, "/api/v1/payments")
		if w.Code != http.StatusForbidden {
			t.Errorf("Expected status 403, got %d: %s", w.Code, w.Body.String())
		}
		if handlerCalled {
			t.Error("Expected handler NOT to be called after 403")
		}
		expected := `{"code":403,"message":"requested path is not allowed"}`
		if strings.TrimSpace(w.Body.String()) != expected {
			t.Errorf("Expected body %s, got %s", expected, w.Body.String())
		}
	})

	t.Run("SegmentBoundaryNotMatched", func(t *testing.T) {
		handlerCalled = false
		// "/api/v1/orders" prefix must not match "/api/v1/orders2"
		w := doSignedGET(t, restrictedCred.AccessKey, restrictedCred.SecretKey, "/api/v1/orders2")
		if w.Code != http.StatusForbidden {
			t.Errorf("Expected status 403, got %d: %s", w.Code, w.Body.String())
		}
		if handlerCalled {
			t.Error("Expected handler NOT to be called after 403")
		}
	})
}

// TestAllowedPathsOnAuthFailed tests that OnAuthFailed receives an error
// satisfying errors.Is(err, ErrAccessDenied) on authorization failure.
func TestAllowedPathsOnAuthFailed(t *testing.T) {
	gin.SetMode(gin.TestMode)

	restrictedCred := &Credential{
		AccessKey:    "restricted-ak-001",
		SecretKey:    "restricted-sk-secret-001",
		Label:        "restricted-service",
		Enabled:      true,
		AllowedPaths: []string{"/api/v1/orders"},
	}
	store := NewMemoryStore([]*Credential{restrictedCred})
	nonceStore := NewMemoryNonceStore()
	defer nonceStore.Stop()
	verifier := NewVerifier(store, nonceStore, nil)

	var capturedErr error
	opt := &MiddlewareOption{
		OnAuthFailed: func(c *gin.Context, err error) {
			capturedErr = err
			c.JSON(http.StatusForbidden, gin.H{"code": http.StatusForbidden, "message": err.Error()})
		},
	}

	router := gin.New()
	router.Use(AKSKAuthMiddleware(verifier, opt))
	router.GET("/api/v1/payments", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	signer := NewSigner(restrictedCred.AccessKey, restrictedCred.SecretKey)
	req, err := http.NewRequest("GET", "/api/v1/payments", nil)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	if err := signer.Sign(req); err != nil {
		t.Fatalf("Failed to sign request: %v", err)
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("Expected status 403, got %d: %s", w.Code, w.Body.String())
	}
	if !errors.Is(capturedErr, ErrAccessDenied) {
		t.Errorf("Expected capturedErr to satisfy errors.Is(err, ErrAccessDenied), got %v", capturedErr)
	}
}
```

注：`SegmentBoundaryNotMatched` 子测试请求的 `/api/v1/orders2` 未注册路由——中间件在路由匹配前（全局 Use）已 `Abort`，仍会返回 403 而非 404，这正是断言点。

- [x] **Step 2: 运行测试确认失败**

Run: `go test ./auth -run 'TestAllowedPaths' -v`
Expected: 编译失败，`unknown field 'AllowedPaths' in struct literal`

- [x] **Step 3: 写最小实现**

3a. `auth/store.go` 的 `Credential` 结构体，在 `Enabled` 字段后追加：

```go
	// AllowedPaths lists the path prefixes this credential may access,
	// matched per path segment (e.g. "/api/v1/orders" covers
	// "/api/v1/orders/123" but not "/api/v1/orders2").
	// Empty or nil means all paths are allowed (backward compatible).
	AllowedPaths []string
```

3b. `auth/middleware.go`：新增包级函数 `handleAuthFailure`（放在 `AKSKAuthMiddleware` 之后、`defaultAuthFailedHandler` 之前）：

```go
// handleAuthFailure invokes the custom or default failure handler and
// aborts the request chain. It is shared by authentication and
// authorization failures.
func handleAuthFailure(c *gin.Context, opt *MiddlewareOption, err error) {
	if opt != nil && opt.OnAuthFailed != nil {
		opt.OnAuthFailed(c, err)
	} else {
		defaultAuthFailedHandler(c, err)
	}
	c.Abort()
}
```

3c. `auth/middleware.go`：将 `AKSKAuthMiddleware` 内请求处理逻辑改为（原「认证失败」内联块被 `handleAuthFailure` 取代，行为不变；新增授权检查）：

```go
	return func(c *gin.Context) {
		// Check if authentication should be skipped
		if opt != nil && opt.Skipper != nil && opt.Skipper(c) {
			c.Next()
			return
		}

		// Verify the request
		cred, err := verifier.Verify(c.Request)
		if err != nil {
			handleAuthFailure(c, opt, err)
			return
		}

		// Authorization: AllowedPaths restricts accessible path prefixes
		// (empty means allow all, backward compatible).
		if !pathAllowed(cred.AllowedPaths, c.Request.URL.Path) {
			handleAuthFailure(c, opt, ErrAccessDenied)
			return
		}

		// Authentication succeeded
		// Store credential in gin.Context
		c.Set(ginContextKey, cred)

		// Store credential in standard context and update request
		ctx := ContextWithCredential(c.Request.Context(), cred)
		c.Request = c.Request.WithContext(ctx)

		c.Next()
	}
```

同时更新 `AKSKAuthMiddleware` 的文档注释（第 29-30 行附近），在 "stores the authenticated credential" 后补充一句：

```go
// It then enforces the credential's AllowedPaths restriction (if any)
// before the request proceeds.
```

- [x] **Step 4: 运行测试确认通过**

Run: `go test ./auth -run 'TestAllowedPaths|TestPathAllowed|TestErrorToHTTPStatus' -v`
Expected: PASS（Task 1-3 全部测试）

- [x] **Step 5: 跑全量 auth 回归（含 race）**

Run: `go test ./auth -race -v 2>&1 | tail -20`
Expected: 全部 PASS，无 DATA RACE——现有测试（`TestGinMiddlewareIntegration`、`TestSkipperBypass` 等）保持通过，验证向后兼容

- [x] **Step 6: 提交**

```bash
git add auth/store.go auth/middleware.go auth/auth_test.go
git commit -m "feat(auth): Credential.AllowedPaths 按凭证限制可访问路径

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 4: examples/server 演示配置

**Files:**
- Modify: `examples/server/main.go:58-71`（凭证配置块）

- [x] **Step 1: 给 demo-ak 加 AllowedPaths**

将凭证配置改为（test-ak 保持不配置，演示向后兼容；demo-ak 限制为只可访问 `/hello` 与 `/user`，这些是 example 已注册的路由）：

```go
	// Setup AK/SK authentication
	credStore := auth.NewMemoryStore([]*auth.Credential{
		{
			AccessKey: "test-ak",
			SecretKey: "test-sk-1234567890abcdef",
			Label:     "test-client",
			Enabled:   true,
			// 不配置 AllowedPaths = 允许访问全部路径（向后兼容）
		},
		{
			AccessKey:    "demo-ak",
			SecretKey:    "demo-sk-abcdef1234567890",
			Label:        "demo-client",
			Enabled:      true,
			AllowedPaths: []string{"/hello", "/user"}, // 仅允许这些前缀，其余返回 403
		},
	})
```

- [x] **Step 2: 编译验证**

Run: `go build ./examples/...`
Expected: 无输出（编译通过）

- [x] **Step 3: 提交**

```bash
git add examples/server/main.go
git commit -m "feat(examples): demo-ak 演示 AllowedPaths 路径限制

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 5: 模块文档更新

**Files:**
- Modify: `docs/modules/auth.md`

- [x] **Step 1: 更新 Credential 结构体文档（约 21-27 行）**

```go
// Credential 凭证结构体
type Credential struct {
    AccessKey   string     // AK，公开标识，随请求传输
    SecretKey   string     // SK，私钥，仅服务端存储，永不传输
    Label       string     // 描述，如 "nsp-order-service"
    Enabled     bool       // 是否启用，false 时拒绝认证
    AllowedPaths []string  // 允许访问的路径前缀（按路径段匹配）；空 = 允许全部（默认，向后兼容）
}
```

- [x] **Step 2: 在「功能说明」列表（第 9-12 行）末尾追加一项**

```markdown
- **API 访问限制**：按凭证配置允许的路径前缀（`AllowedPaths`），未配置则允许全部
```

- [x] **Step 3: 在「注意事项」之前新增一节「API 访问限制（AllowedPaths）」**

```markdown
---

## API 访问限制（AllowedPaths）

`Credential.AllowedPaths` 配置该凭证允许访问的**路径前缀**，采用按路径段匹配：

- `/api/v1/orders` 允许 `/api/v1/orders` 和 `/api/v1/orders/123`，**不**允许 `/api/v1/orders2`
- `/api/v1/`（尾斜杠）允许 `/api/v1/` 下所有路径
- **空 / 未配置 = 允许全部路径**（默认行为，向后兼容，现有业务零改动）
- query 不参与匹配；`Skipper` 豁免的路径同时豁免授权检查

访问未授权路径返回 `403`：

```json
{"code": 403, "message": "requested path is not allowed"}
```

配置示例：

```go
credStore := auth.NewMemoryStore([]*auth.Credential{
    {
        AccessKey:    "order-service-ak",
        SecretKey:    "order-service-sk-32-characters!",
        Label:        "order-service",
        Enabled:      true,
        AllowedPaths: []string{"/api/v1/orders"}, // 只允许订单相关 API
    },
})
```

热更新：`MemoryStore.Add(cred)` 按 AK 整体覆盖凭证（含 `AllowedPaths`）。
```

- [x] **Step 4: 在「错误码映射」表（约 385-397 行）`ErrSignatureMismatch` 行后追加**

```markdown
| `ErrAccessDenied` | 403 | 凭证未获授权访问该路径（AllowedPaths 限制） |
```

- [x] **Step 5: 提交**

```bash
git add docs/modules/auth.md
git commit -m "docs(auth): 补充 AllowedPaths API 访问限制文档

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 6: 全量验证

- [x] **Step 1: 全仓库测试（含 race）**

Run: `go test ./... -race 2>&1 | tail -20`
Expected: 全部 ok，FAIL 0（不依赖 PG/Redis；pre-commit 钩子此前已验证同样命令可跑通）
Actual（2026-10-13）：除 saga 包 `TestIntegration_*` 外全部 ok（含 `./auth -race`）。集成测试失败均为 `dial tcp [::1]:5432: connection refused`——本机无 PG 的已知环境限制（与 pre-commit 钩子跳过 TestIntegration 的原因一致），非本次改动引入。

- [x] **Step 2: 竞态与格式检查**

Run: `go vet ./auth ./examples/... && gofmt -l auth examples`
Expected: 无输出（vet 通过、gfmt 无未格式化文件）
Actual（2026-10-13）：vet 通过；`gofmt -l` 列出的 3 个 examples 文件偏差已核实为 main 上既有（doc 注释风格，波及 config/viper.go、logger/* 等未改动文件），本次新增行经 `gofmt -d` 确认无新偏差。auth 包干净。

- [ ] **Step 3: 验证完成后等待用户决定是否提交代码（创建 PR）**

按 CLAUDE.md 约定，push + PR 需用户明确提出。若用户说"提交代码"：`git push -u origin feat/auth-allowedpaths` → `gh pr create`（注意：当前环境 gh 未认证，需用户先行认证或手动创建 PR）。

---

## 自审记录

- **Spec 覆盖**：设计文档全部决策项（字段、匹配语义、403、哨兵错误、OnAuthFailed 复用、Skipper 豁免、热更新、测试策略、文档）分别落在 Task 1-5；无遗漏。
- **占位符扫描**：所有步骤含完整代码/命令/预期输出，无 TBD/TODO。
- **类型一致性**：`pathAllowed([]string, string) bool`、`matchPathPrefix(string, string) bool`、`handleAuthFailure(*gin.Context, *MiddlewareOption, error)`、`ErrAccessDenied`、`AllowedPaths []string` 在各任务与测试中签名一致。
