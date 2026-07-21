# Saga 事务级 LastError 语义优化实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让 `TransactionStatus.LastError` 在补偿成功时保留正向失败的根因（步骤定位+错误），补偿失败时记录带固定前缀的补偿失败信息。

**Architecture:** 单字段语义重定义（设计文档方案 A）：`executeCompensation` 收尾时不再用固定文案覆盖 `LastError`；同时升级 `triggerCompensation` 的步骤失败 reason，统一为 `step[<i>] <name> failed: <step.LastError>`。无 DB 迁移。

**Tech Stack:** Go、PostgreSQL（集成测试依赖 `TEST_DSN`）、仓库自带 `logger`/`saga` 包。

**设计文档:** `docs/superpowers/specs/2026-07-21-saga-tx-lasterror-semantics-design.md`

**前置说明:**
- 所有 git 操作（建分支、提交、PR）执行前需用户确认；分支名 `fix/saga-tx-lasterror-semantics`，禁止直接推 `main`。
- 工作区现有未提交改动（`examples/saga-demo/main.go` 的两个失败场景演示 + 根目录 `saga-demo` 二进制）。演示代码属于本计划 Task 6 的一部分，应随分支提交；`saga-demo` 二进制不提交。
- 集成测试命令：`TEST_DSN="$TEST_DSN" go test ./saga -run <用例名> -v`；运行环境若有 Go build cache 写限制，前置 `GOCACHE=/tmp/go-build`。

---

### Task 1: 创建特性分支

**Files:** 无（git 操作）

- [ ] **Step 1: 确认当前工作区状态**

Run: `git status --short`
Expected: 可见 `M examples/saga-demo/main.go` 与 `?? saga-demo`、`?? docs/superpowers/`（设计/计划文档）

- [ ] **Step 2: 创建分支（先获用户确认）**

```bash
git checkout -b fix/saga-tx-lasterror-semantics
```

- [ ] **Step 3: 提交设计文档与既有 demo 演示代码**

```bash
git add docs/superpowers/specs/2026-07-21-saga-tx-lasterror-semantics-design.md docs/superpowers/plans/2026-07-21-saga-tx-lasterror-semantics.md examples/saga-demo/main.go
git commit -m "docs: add saga tx LastError semantics design and demo failure scenarios"
```

---

### Task 2: executor 补偿错误链去重

**Files:**
- Modify: `saga/executor.go:384-390`
- Test: `saga/executor_http_client_test.go:321-351`（`TestCompensateStepFailsWhenResponseCodeNonZero`）

- [ ] **Step 1: 先更新单测，断言错误原因只出现一次**

在 `TestCompensateStepFailsWhenResponseCodeNonZero` 的既有断言后追加：

```go
	if got := strings.Count(err.Error(), `response code="123"`); got != 1 {
		t.Fatalf("expected cause to appear exactly once, got %d in %v", got, err)
	}
```

- [ ] **Step 2: 运行单测确认失败**

Run: `go test ./saga -run TestCompensateStepFailsWhenResponseCodeNonZero -v`
Expected: FAIL（`expected cause to appear exactly once, got 2`）——现状 `fmt.Errorf("%s: %w: %w", errMsg, ErrCompensationFailed, lastErr)` 使原因重复堆叠

- [ ] **Step 3: 修改 `saga/executor.go:384-390` 为单层包装**

将：

```go
	// All retries exhausted
	errMsg := fmt.Sprintf("compensation failed after %d retries: %v", maxRetries, lastErr)
	_ = e.updateStepStatus(ctx, step.ID, StepStatusFailed, errMsg)
	if lastErr != nil {
		return fmt.Errorf("%s: %w: %w", errMsg, ErrCompensationFailed, lastErr)
	}
	return fmt.Errorf("%s: %w", errMsg, ErrCompensationFailed)
```

改为：

```go
	// All retries exhausted
	errMsg := fmt.Sprintf("compensation failed after %d retries: %v", maxRetries, lastErr)
	_ = e.updateStepStatus(ctx, step.ID, StepStatusFailed, errMsg)
	return fmt.Errorf("%s: %w", errMsg, ErrCompensationFailed)
```

说明：`errMsg` 已含 `lastErr` 文本；`errors.Is(err, ErrCompensationFailed)` 行为不变。

- [ ] **Step 4: 运行单测确认通过**

Run: `go test ./saga -run TestCompensateStepFailsWhenResponseCodeNonZero -v`
Expected: PASS

- [ ] **Step 5: 跑 executor 相关单测回归**

Run: `go test ./saga -run 'TestCompensate|TestExecuteStep|TestPoll' -v`
Expected: 全部 PASS

- [ ] **Step 6: 提交**

```bash
git add saga/executor.go saga/executor_http_client_test.go
git commit -m "fix(saga): deduplicate compensation error chain wrapping"
```

---

### Task 3: 新增两个集成测试（先失败）

**Files:**
- Test: `saga/saga_integration_test.go`（追加到文件末尾；文件已有 helper：`testDSN`、`cleanTables`、`newTestEngine`、`waitForStatus`、`writeIntegrationSuccessEnvelope`，见 `saga/saga_integration_test.go:35-115`）

- [ ] **Step 1: 追加两个测试函数**

```go
// ---------------------------------------------------------------------------
// TC-14  Forward fail + compensation OK → LastError keeps root cause
// ---------------------------------------------------------------------------

func TestIntegration_ForwardFailCompensateOKLastError(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/stock/deduct"):
			writeIntegrationSuccessEnvelope(t, w, map[string]any{"deducted": true})
		case strings.Contains(r.URL.Path, "/stock/rollback"):
			writeIntegrationSuccessEnvelope(t, w, nil)
		case strings.Contains(r.URL.Path, "/orders") && r.Method == "POST":
			// 业务失败封套：HTTP 200 但 code != "0"
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"code":"4001","message":"insufficient balance"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer svc.Close()

	engine := newTestEngine(t, "tc14-inst1")
	cleanTables(t, engine.DB())
	ctx := context.Background()
	engine.Start(ctx)
	defer engine.Stop()

	def, err := NewSaga("tc14-forward-fail-comp-ok").
		AddStep(Step{
			Name: "扣减库存", Type: StepTypeSync, MaxRetry: 1,
			ActionMethod: "POST", ActionURL: svc.URL + "/stock/deduct",
			ActionPayload:    map[string]any{"item_id": "SKU-001"},
			CompensateMethod: "POST", CompensateURL: svc.URL + "/stock/rollback",
		}).
		AddStep(Step{
			Name: "创建订单", Type: StepTypeSync, MaxRetry: 1,
			ActionMethod: "POST", ActionURL: svc.URL + "/orders",
			ActionPayload:    map[string]any{"user_id": "U-001"},
			CompensateMethod: "POST", CompensateURL: svc.URL + "/orders/cancel",
		}).
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	txID, err := engine.Submit(ctx, def)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	st, err := waitForStatus(ctx, engine, txID, 30*time.Second, "failed")
	if err != nil {
		t.Fatalf("TC-14 FAIL: %v", err)
	}

	// 新语义：补偿成功时，LastError 保留正向失败根因（步骤定位+错误）
	if !strings.Contains(st.LastError, "创建订单") || !strings.Contains(st.LastError, "4001") {
		t.Fatalf("TC-14 FAIL: LastError should contain failed step name and cause, got %q", st.LastError)
	}
	if strings.Contains(st.LastError, "compensation completed") {
		t.Fatalf("TC-14 FAIL: LastError should not be overwritten by compensation note, got %q", st.LastError)
	}
	if len(st.Steps) != 2 {
		t.Fatalf("TC-14 FAIL: expected 2 steps, got %d", len(st.Steps))
	}
	if st.Steps[0].Status != "compensated" {
		t.Fatalf("TC-14 FAIL: step[0] expected compensated, got %s", st.Steps[0].Status)
	}
	if st.Steps[1].Status != "failed" || !strings.Contains(st.Steps[1].LastError, "4001") {
		t.Fatalf("TC-14 FAIL: step[1] expected failed with cause, got %s / %q", st.Steps[1].Status, st.Steps[1].LastError)
	}
	t.Logf("TC-14 PASS: txID=%s LastError=%q", txID, st.LastError)
}

// ---------------------------------------------------------------------------
// TC-15  Forward fail + compensation also fails → LastError records compensation failure
// ---------------------------------------------------------------------------

func TestIntegration_ForwardFailCompensateFailLastError(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/stock/deduct"):
			writeIntegrationSuccessEnvelope(t, w, map[string]any{"deducted": true})
		case strings.Contains(r.URL.Path, "/stock/rollback"):
			// 补偿动作也返回业务失败
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"code":"5001","message":"release failed"}`))
		case strings.Contains(r.URL.Path, "/orders") && r.Method == "POST":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"code":"4001","message":"insufficient balance"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer svc.Close()

	engine := newTestEngine(t, "tc15-inst1")
	cleanTables(t, engine.DB())
	ctx := context.Background()
	engine.Start(ctx)
	defer engine.Stop()

	def, err := NewSaga("tc15-forward-fail-comp-fail").
		AddStep(Step{
			Name: "扣减库存", Type: StepTypeSync, MaxRetry: 1,
			ActionMethod: "POST", ActionURL: svc.URL + "/stock/deduct",
			ActionPayload:    map[string]any{"item_id": "SKU-001"},
			CompensateMethod: "POST", CompensateURL: svc.URL + "/stock/rollback",
		}).
		AddStep(Step{
			Name: "创建订单", Type: StepTypeSync, MaxRetry: 1,
			ActionMethod: "POST", ActionURL: svc.URL + "/orders",
			ActionPayload:    map[string]any{"user_id": "U-001"},
			CompensateMethod: "POST", CompensateURL: svc.URL + "/orders/cancel",
		}).
		Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	txID, err := engine.Submit(ctx, def)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	st, err := waitForStatus(ctx, engine, txID, 30*time.Second, "failed")
	if err != nil {
		t.Fatalf("TC-15 FAIL: %v", err)
	}

	// 新语义：补偿失败时，LastError 带固定前缀并记录补偿失败信息
	if !strings.HasPrefix(st.LastError, "compensation partially failed") {
		t.Fatalf("TC-15 FAIL: LastError should keep machine-greppable prefix, got %q", st.LastError)
	}
	if !strings.Contains(st.LastError, "扣减库存") || !strings.Contains(st.LastError, "5001") {
		t.Fatalf("TC-15 FAIL: LastError should contain compensated step name and cause, got %q", st.LastError)
	}
	if len(st.Steps) != 2 {
		t.Fatalf("TC-15 FAIL: expected 2 steps, got %d", len(st.Steps))
	}
	if st.Steps[0].Status != "failed" || !strings.HasPrefix(st.Steps[0].LastError, "compensation failed after") {
		t.Fatalf("TC-15 FAIL: step[0] expected compensation failure, got %s / %q", st.Steps[0].Status, st.Steps[0].LastError)
	}
	if st.Steps[1].Status != "failed" || !strings.Contains(st.Steps[1].LastError, "4001") {
		t.Fatalf("TC-15 FAIL: step[1] expected forward failure, got %s / %q", st.Steps[1].Status, st.Steps[1].LastError)
	}
	t.Logf("TC-15 PASS: txID=%s LastError=%q", txID, st.LastError)
}
```

- [ ] **Step 2: 运行两个新用例确认失败**

Run: `TEST_DSN="$TEST_DSN" go test ./saga -run 'TestIntegration_ForwardFailCompensate' -v`
Expected: 两个用例均 FAIL——TC-14 报 `LastError should contain failed step name and cause, got "compensation completed"`；TC-15 报 `LastError should contain compensated step name and cause, got "compensation partially failed, manual intervention required"`

---

### Task 4: coordinator 语义实现（使 Task 3 测试通过）

**Files:**
- Modify: `saga/coordinator.go:404-407`（同步步骤失败触发点）
- Modify: `saga/coordinator.go:602-608`（异步步骤失败触发点）
- Modify: `saga/coordinator.go:682-749`（`executeCompensation`）

- [ ] **Step 1: 升级同步步骤失败的触发 reason（`coordinator.go:404-407`）**

将：

```go
		case StepStatusFailed:
			// Trigger compensation and continue loop to handle compensating status
			c.triggerCompensation(ctx, tx, "step failed: "+step.Name)
			return true // Continue loop to process compensation
```

改为：

```go
		case StepStatusFailed:
			// Trigger compensation and continue loop to handle compensating status.
			// Reason carries step identity + cause so it can survive as the
			// transaction's final LastError (see executeCompensation).
			c.triggerCompensation(ctx, tx, fmt.Sprintf("step[%d] %s failed: %s", step.Index, step.Name, step.LastError))
			return true // Continue loop to process compensation
```

- [ ] **Step 2: 升级异步步骤失败的触发 reason（`coordinator.go:602-608`）**

将：

```go
	case StepStatusFailed:
		reason := latestStep.LastError
		if reason == "" {
			reason = "async step failed"
		}
		c.triggerCompensation(ctx, tx, reason)
		return true
```

改为：

```go
	case StepStatusFailed:
		reason := fmt.Sprintf("step[%d] %s failed: %s", latestStep.Index, latestStep.Name, latestStep.LastError)
		if latestStep.LastError == "" {
			reason = "async step failed"
		}
		c.triggerCompensation(ctx, tx, reason)
		return true
```

- [ ] **Step 3: 改造 `executeCompensation`（`coordinator.go:682-749`）**

函数开头（`var toCompensate []*Step` 声明之前）插入原因捕获：

```go
	// Capture the trigger reason persisted by triggerCompensation: it is the root
	// cause and must remain the final LastError when all compensations succeed.
	reason := tx.LastError
	if latest, err := c.store.GetTransaction(ctx, tx.ID); err == nil && latest != nil {
		reason = latest.LastError
	}
```

补偿循环中记录第一个补偿失败（紧挨现有 `allCompensated = false` 之后）：

```go
			allCompensated = false
			if firstCompErr == nil {
				firstCompErr = fmt.Errorf("step[%d] %s: %w", step.Index, step.Name, err)
			}
```

并在循环前声明：

```go
	allCompensated := true
	var firstCompErr error
```

收尾状态更新（替换 `saga/coordinator.go:731-748` 的 if/else 两个 `UpdateTransactionStatus` 调用）：

```go
	// Update transaction status. Keep the root cause when compensation fully
	// succeeded; otherwise record the first compensation failure with a
	// machine-greppable prefix for alerting.
	if allCompensated {
		if err := c.store.UpdateTransactionStatus(ctx, tx.ID, TxStatusFailed, reason); err != nil {
			c.log.ErrorContext(ctx, "failed to mark transaction as failed after compensation",
				appendTransactionLogFields([]any{
					logger.FieldError, err,
				}, tx)...,
			)
		}
	} else {
		lastError := fmt.Sprintf("compensation partially failed: %v", firstCompErr)
		if err := c.store.UpdateTransactionStatus(ctx, tx.ID, TxStatusFailed, lastError); err != nil {
			c.log.ErrorContext(ctx, "failed to persist partially failed compensation state",
				appendTransactionLogFields([]any{
					logger.FieldError, err,
				}, tx)...,
			)
		}
	}
```

- [ ] **Step 4: 编译与静态检查**

Run: `go vet ./saga`
Expected: 无输出

- [ ] **Step 5: 运行 Task 3 的两个用例确认通过**

Run: `TEST_DSN="$TEST_DSN" go test ./saga -run 'TestIntegration_ForwardFailCompensate' -v`
Expected: TC-14、TC-15 均 PASS

- [ ] **Step 6: saga 包全量回归**

Run: `TEST_DSN="$TEST_DSN" go test ./saga`
Expected: 全部 PASS（含既有 TC-01~TC-13、单测）

- [ ] **Step 7: 提交**

```bash
git add saga/coordinator.go saga/saga_integration_test.go
git commit -m "fix(saga): keep root cause in tx LastError after compensation"
```

---

### Task 5: demo 注释与预期输出更新 + 实跑验证

**Files:**
- Modify: `examples/saga-demo/main.go:412-414`（场景 1 注释）
- Modify: `examples/saga-demo/main.go:429-432`（场景 2 注释）

- [ ] **Step 1: 更新场景 1 注释**

将 `examples/saga-demo/main.go:412-414`：

```go
// 场景 1：正向失败，反向补偿成功
// 预期：事务 failed；正向失败步骤（支付扣款）failed 且 LastError 为真实失败原因；
// 被补偿步骤（预占库存）compensated；事务级 LastError 当前实现为 "compensation completed"。
```

改为：

```go
// 场景 1：正向失败，反向补偿成功
// 预期：事务 failed；正向失败步骤（支付扣款）failed 且 LastError 为真实失败原因；
// 被补偿步骤（预占库存）compensated；事务级 LastError 保留正向失败根因（step[1] ... code="4001"）。
```

- [ ] **Step 2: 更新场景 2 注释**

将 `examples/saga-demo/main.go:429-432`：

```go
// 场景 2：正向失败，反向补偿也失败
// 预期：事务 failed；正向失败步骤 failed 且 LastError 为正向失败原因；
// 补偿失败步骤 failed 且 LastError 以 "compensation failed after" 开头；
// 事务级 LastError 当前实现为 "compensation partially failed, manual intervention required"。
```

改为：

```go
// 场景 2：正向失败，反向补偿也失败
// 预期：事务 failed；正向失败步骤 failed 且 LastError 为正向失败原因；
// 补偿失败步骤 failed 且 LastError 以 "compensation failed after" 开头；
// 事务级 LastError 以 "compensation partially failed" 前缀记录第一个补偿失败。
```

- [ ] **Step 3: 实跑 demo 验证两种场景输出**

Run: `SAGA_EXAMPLE_DSN="postgres://postgres:postgres@127.0.0.1:5432/testdb?sslmode=disable" go run ./examples/saga-demo 2>&1 | sed -n '/Failure 场景 1/,$p'`

Expected:
- 场景 1：`status.LastError = "step[1] 支付扣款 failed: HTTP 200: response code=\"4001\": ..."`
- 场景 2：`status.LastError = "compensation partially failed: step[0] 预占库存: compensation failed after 1 retries: ..."`（错误原因不再重复堆叠）

- [ ] **Step 4: 提交**

```bash
git add examples/saga-demo/main.go
git commit -m "docs(demo): update failure scenario expectations for new LastError semantics"
```

---

### Task 6: 文档同步

**Files:**
- Modify: `AGENTS.md`（Saga 模块"当前实现细节"一节）
- Modify: `docs/saga.md`
- Modify: `docs/modules/saga.md`
- Modify: `saga/README.md`

- [ ] **Step 1: 定位所有旧语义描述**

Run: `grep -n 'LastError\|compensation completed\|compensation partially failed' AGENTS.md docs/saga.md docs/modules/saga.md saga/README.md`

- [ ] **Step 2: 将匹配处更新为新语义（统一表述）**

统一表述为：

> 事务终态 `LastError` 语义：补偿全部成功时保留触发补偿的根因（步骤失败时为 `step[<i>] <name> failed: <原因>`；超时触发时为超时原因）；存在补偿失败时为 `compensation partially failed: step[<i>] <name>: <第一个补偿失败错误>`（保留固定前缀供监控 grep）。步骤级 `LastError` 语义不变。

- [ ] **Step 3: 复核改动**

Run: `git diff AGENTS.md docs/saga.md docs/modules/saga.md saga/README.md`
Expected: 仅 LastError 语义相关段落变更，无其他内容被顺手改动

- [ ] **Step 4: 提交**

```bash
git add AGENTS.md docs/saga.md docs/modules/saga.md saga/README.md
git commit -m "docs: sync saga tx LastError semantics"
```

---

### Task 7: 推送与 PR（需用户确认）

- [ ] **Step 1: 推送分支**

```bash
git push -u origin fix/saga-tx-lasterror-semantics
```

- [ ] **Step 2: 创建 PR**

```bash
gh pr create --base main --title "fix(saga): keep root cause in tx LastError after compensation" --body "设计文档：docs/superpowers/specs/2026-07-21-saga-tx-lasterror-semantics-design.md"
```

- [ ] **Step 3: 清理本地编译产物（不提交）**

确认根目录 `saga-demo` 二进制未被任何提交包含：`git ls-files | grep -x saga-demo` 应无输出。

---

## Self-Review 结论

- **Spec 覆盖**：语义规则（Task 4）、错误链去重（Task 2）、测试（Task 3/4）、demo（Task 5）、文档（Task 6）、Git 流程（Task 1/7）——设计文档 §4-§10 均有对应任务。
- **占位符**：无 TBD/TODO；所有代码步骤含完整代码与命令。
- **类型一致性**：`firstCompErr error`、`reason string` 在 Task 4 各 Step 间一致；测试 helper 名称与 `saga/saga_integration_test.go:35-115` 现存定义一致。
