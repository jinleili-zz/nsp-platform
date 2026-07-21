package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/saga"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dsn, source := exampleDSN()
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "missing PostgreSQL DSN: set SAGA_EXAMPLE_DSN (or TEST_DSN)")
		os.Exit(1)
	}

	baseURL, demoSvc, shutdownDemoService, err := startDemoService()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start demo service: %v\n", err)
		os.Exit(1)
	}
	defer shutdownDemoService(context.Background())

	// 用 captureLogger 包裹平台 logger：原始日志照常输出，同时收集 error 级日志，
	// 供失败场景演示结束后集中展示
	errCap := newErrLogCapture(logger.Platform())

	engine, err := saga.NewEngine(&saga.Config{
		DSN:               dsn,
		WorkerCount:       2,
		PollBatchSize:     10,
		PollScanInterval:  200 * time.Millisecond,
		CoordScanInterval: 300 * time.Millisecond,
		HTTPTimeout:       5 * time.Second,
		InstanceID:        fmt.Sprintf("saga-demo-%d", os.Getpid()),
		Logger:            errCap,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "create saga engine: %v\n", err)
		os.Exit(1)
	}
	defer engine.Stop()

	migrationPath, err := ensureSagaSchema(engine)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ensure saga schema: %v\n", err)
		os.Exit(1)
	}

	if err := engine.Start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "start saga engine: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("=== NSP Saga Demo ===")
	fmt.Printf("Using DSN from %s\n", source)
	fmt.Printf("Loaded schema from %s\n", migrationPath)
	fmt.Printf("Demo service: %s\n", baseURL)

	if err := runSubmitExample(ctx, engine, baseURL); err != nil {
		fmt.Fprintf(os.Stderr, "submit demo failed: %v\n", err)
		os.Exit(1)
	}

	if err := runSubmitAndWaitExample(ctx, engine, baseURL); err != nil {
		fmt.Fprintf(os.Stderr, "submit-and-wait demo failed: %v\n", err)
		os.Exit(1)
	}

	if err := runForwardFailCompensateOKExample(ctx, engine, baseURL, demoSvc, errCap); err != nil {
		fmt.Fprintf(os.Stderr, "failure demo (compensate ok) failed: %v\n", err)
		os.Exit(1)
	}

	if err := runForwardFailCompensateFailExample(ctx, engine, baseURL, demoSvc, errCap); err != nil {
		fmt.Fprintf(os.Stderr, "failure demo (compensate fail) failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("\nDemo complete.")
}

type demoService struct {
	asyncSeq atomic.Int32
	syncSeq  atomic.Int32

	mu               sync.Mutex
	pollCount        map[string]int
	forcePaymentFail bool // 由 DEMO_FORCE_FAIL 初始化，也可在运行时通过 setForcePaymentFail 切换
	forceReleaseFail bool // 打开后 /inventory/release（补偿动作）返回业务失败，用于演示补偿失败
}

func newDemoService() *demoService {
	return &demoService{
		pollCount:        make(map[string]int),
		forcePaymentFail: os.Getenv("DEMO_FORCE_FAIL") == "1",
		forceReleaseFail: os.Getenv("DEMO_FORCE_RELEASE_FAIL") == "1",
	}
}

func (s *demoService) setForcePaymentFail(v bool) {
	s.mu.Lock()
	s.forcePaymentFail = v
	s.mu.Unlock()
}

func (s *demoService) paymentFailEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forcePaymentFail
}

func (s *demoService) setForceReleaseFail(v bool) {
	s.mu.Lock()
	s.forceReleaseFail = v
	s.mu.Unlock()
}

func (s *demoService) releaseFailEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forceReleaseFail
}

func (s *demoService) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/inventory/reserve":
		id := s.syncSeq.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{
			"code":           0,
			"reservation_id": fmt.Sprintf("RSV-%03d", id),
			"status":         "reserved",
		})
	case "/inventory/release":
		if s.releaseFailEnabled() {
			// 补偿动作业务失败封套：code != 0，executor 会重试后判定补偿失败
			writeJSON(w, http.StatusOK, map[string]any{
				"code":    5001,
				"message": "release failed: reservation locked by another job",
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"code": 0, "status": "released"})
	case "/orders/create":
		id := s.syncSeq.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{
			"code":     0,
			"order_id": fmt.Sprintf("ORD-%03d", id),
			"status":   "created",
		})
	case "/orders/cancel":
		writeJSON(w, http.StatusOK, map[string]any{"code": 0, "status": "cancelled"})
	case "/devices/apply":
		taskID := fmt.Sprintf("TASK-%03d", s.asyncSeq.Add(1))

		s.mu.Lock()
		s.pollCount[taskID] = 0
		s.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"code":     0,
			"task_id":  taskID,
			"accepted": true,
		})
	case "/devices/status":
		taskID := r.URL.Query().Get("task_id")
		if taskID == "" {
			http.Error(w, "missing task_id", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		count, ok := s.pollCount[taskID]
		if !ok {
			s.mu.Unlock()
			http.Error(w, "unknown task_id", http.StatusNotFound)
			return
		}
		count++
		s.pollCount[taskID] = count
		s.mu.Unlock()

		status := "pending"
		if count >= 3 {
			status = "success"
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"code":       0,
			"task_id":    taskID,
			"status":     status,
			"poll_count": count,
		})
	case "/devices/rollback":
		writeJSON(w, http.StatusOK, map[string]any{"code": 0, "status": "rolledback"})
	case "/payments/charge":
		id := s.syncSeq.Add(1)
		if s.paymentFailEnabled() {
			// 业务失败封套：code != 0 触发 executor 判定子事务失败
			writeJSON(w, http.StatusOK, map[string]any{
				"code":    4001,
				"message": "insufficient balance",
				"pay_id":  fmt.Sprintf("PAY-%03d", id),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"code":   0,
			"pay_id": fmt.Sprintf("PAY-%03d", id),
			"status": "paid",
		})
	case "/payments/refund":
		writeJSON(w, http.StatusOK, map[string]any{"code": 0, "status": "refunded"})
	default:
		http.NotFound(w, r)
	}
}

func startDemoService() (string, *demoService, func(context.Context) error, error) {
	service := newDemoService()
	server := &http.Server{
		Handler:      http.HandlerFunc(service.handler),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, err
	}

	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "demo service stopped unexpectedly: %v\n", err)
		}
	}()

	return "http://" + listener.Addr().String(), service, server.Shutdown, nil
}

func exampleDSN() (string, string) {
	if v := os.Getenv("SAGA_EXAMPLE_DSN"); v != "" {
		return v, "SAGA_EXAMPLE_DSN"
	}
	if v := os.Getenv("TEST_DSN"); v != "" {
		return v, "TEST_DSN"
	}
	return "", ""
}

func ensureSagaSchema(engine *saga.Engine) (string, error) {
	migrationPath, migrationSQL, err := loadSagaMigration()
	if err != nil {
		return "", err
	}

	if _, err := engine.DB().Exec(string(migrationSQL)); err != nil {
		return "", fmt.Errorf("execute migration %s: %w", migrationPath, err)
	}

	return migrationPath, nil
}

func loadSagaMigration() (string, []byte, error) {
	candidates := []string{
		filepath.Join("saga", "migrations", "saga.sql"),
		filepath.Join("..", "..", "saga", "migrations", "saga.sql"),
	}

	var lastErr error
	for _, path := range candidates {
		content, err := os.ReadFile(path)
		if err == nil {
			return path, content, nil
		}
		lastErr = err
	}

	return "", nil, fmt.Errorf("read saga migration file: %w", lastErr)
}

func runSubmitExample(ctx context.Context, engine *saga.Engine, baseURL string) error {
	fmt.Println("\n--- Submit: immediate return, caller polls Query ---")

	def, err := saga.NewSaga("demo-submit-async").
		AddStep(saga.Step{
			Name:              "下发设备配置",
			Type:              saga.StepTypeAsync,
			ActionMethod:      "POST",
			ActionURL:         baseURL + "/devices/apply",
			ActionPayload:     map[string]any{"device_id": "DEV-001", "profile": "edge"},
			CompensateMethod:  "POST",
			CompensateURL:     baseURL + "/devices/rollback",
			CompensatePayload: map[string]any{"device_id": "DEV-001"},
			PollURL:           baseURL + "/devices/status?task_id={action_response.task_id}",
			PollMethod:        "GET",
			PollIntervalSec:   1,
			PollMaxTimes:      10,
			PollSuccessPath:   "$.status",
			PollSuccessValue:  "success",
			PollFailurePath:   "$.status",
			PollFailureValue:  "failed",
		}).
		Build()
	if err != nil {
		return fmt.Errorf("build submit demo saga: %w", err)
	}

	txID, err := engine.Submit(ctx, def)
	if err != nil {
		return fmt.Errorf("submit async saga: %w", err)
	}

	fmt.Printf("Submit returned immediately. txID=%s\n", txID)

	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	status, err := waitByQuery(waitCtx, engine, txID, 500*time.Millisecond)
	if err != nil {
		return fmt.Errorf("poll query for tx %s: %w", txID, err)
	}
	if status.Status == "failed" {
		if status.LastError != "" {
			return fmt.Errorf("tx %s reached failed terminal state: %s", txID, status.LastError)
		}
		return fmt.Errorf("tx %s reached failed terminal state", txID)
	}

	fmt.Printf("Query observed terminal status. txID=%s status=%s\n", txID, status.Status)
	printSteps(status)
	return nil
}

func runSubmitAndWaitExample(ctx context.Context, engine *saga.Engine, baseURL string) error {
	fmt.Println("\n--- SubmitAndWait: wait for terminal status in one call ---")

	def, err := saga.NewSaga("demo-submit-and-wait-sync").
		WithPayload(map[string]any{
			"sku":   "SKU-001",
			"count": 2,
		}).
		AddStep(saga.Step{
			Name:         "预占库存",
			Type:         saga.StepTypeSync,
			ActionMethod: "POST",
			ActionURL:    baseURL + "/inventory/reserve",
			ActionPayload: map[string]any{
				"sku":   "{transaction.payload.sku}",
				"count": "{transaction.payload.count}",
			},
			CompensateMethod: "POST",
			CompensateURL:    baseURL + "/inventory/release",
			CompensatePayload: map[string]any{
				"sku": "{transaction.payload.sku}",
			},
		}).
		AddStep(saga.Step{
			Name:         "创建订单",
			Type:         saga.StepTypeSync,
			ActionMethod: "POST",
			ActionURL:    baseURL + "/orders/create",
			ActionPayload: map[string]any{
				"sku":   "{transaction.payload.sku}",
				"count": "{transaction.payload.count}",
			},
			CompensateMethod: "POST",
			CompensateURL:    baseURL + "/orders/cancel",
		}).
		Build()
	if err != nil {
		return fmt.Errorf("build submit-and-wait saga: %w", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	txID, status, err := engine.SubmitAndWait(waitCtx, def)
	if err != nil {
		switch {
		case errors.Is(err, saga.ErrTransactionFailed):
			return fmt.Errorf("tx %s reached failed terminal state: %w", txID, err)
		case errors.Is(err, saga.ErrTransactionDisappeared):
			return fmt.Errorf("tx %s disappeared while waiting: %w", txID, err)
		default:
			return fmt.Errorf("submit-and-wait tx %s: %w", txID, err)
		}
	}

	fmt.Printf("SubmitAndWait returned terminal status directly. txID=%s status=%s\n", txID, status.Status)
	printSteps(status)
	return nil
}

// 场景 1：正向失败，反向补偿成功
// 预期：事务 failed；正向失败步骤（支付扣款）failed 且 LastError 为真实失败原因；
// 被补偿步骤（预占库存）compensated；事务级 LastError 当前实现为 "compensation completed"。
func runForwardFailCompensateOKExample(ctx context.Context, engine *saga.Engine, baseURL string, svc *demoService, errCap *errLogCapture) error {
	fmt.Println("\n--- Failure 场景 1: 正向失败 + 补偿成功 ---")
	fmt.Println("打开支付失败开关 -> step[1] /payments/charge 返回业务失败(code=4001) -> step[0] 补偿 /inventory/release 成功")

	svc.setForcePaymentFail(true)
	defer svc.setForcePaymentFail(false)

	def, err := buildFailureSaga(baseURL, 3)
	if err != nil {
		return err
	}
	return runFailureCase(ctx, engine, def, errCap)
}

// 场景 2：正向失败，反向补偿也失败
// 预期：事务 failed；正向失败步骤 failed 且 LastError 为正向失败原因；
// 补偿失败步骤 failed 且 LastError 以 "compensation failed after" 开头；
// 事务级 LastError 当前实现为 "compensation partially failed, manual intervention required"。
func runForwardFailCompensateFailExample(ctx context.Context, engine *saga.Engine, baseURL string, svc *demoService, errCap *errLogCapture) error {
	fmt.Println("\n--- Failure 场景 2: 正向失败 + 补偿也失败 ---")
	fmt.Println("打开支付失败开关 + 库存释放失败开关 -> step[1] 正向失败 -> step[0] 补偿 /inventory/release 也失败(code=5001)")

	svc.setForcePaymentFail(true)
	defer svc.setForcePaymentFail(false)
	svc.setForceReleaseFail(true)
	defer svc.setForceReleaseFail(false)

	// 补偿重试默认 3 次（退避 1s+2s+4s），演示时降为 1 次缩短等待
	def, err := buildFailureSaga(baseURL, 1)
	if err != nil {
		return err
	}
	return runFailureCase(ctx, engine, def, errCap)
}

// buildFailureSaga 构造两步骤 Saga：预占库存（带补偿）-> 支付扣款（必失败，由开关控制）。
// compensateMaxRetry 为库存步骤的补偿重试次数。
func buildFailureSaga(baseURL string, compensateMaxRetry int) (*saga.SagaDefinition, error) {
	def, err := saga.NewSaga("demo-failure-recovery").
		WithPayload(map[string]any{
			"sku":   "SKU-002",
			"count": 1,
		}).
		AddStep(saga.Step{
			Name:             "预占库存",
			Type:             saga.StepTypeSync,
			ActionMethod:     "POST",
			ActionURL:        baseURL + "/inventory/reserve",
			ActionPayload:    map[string]any{"sku": "{transaction.payload.sku}", "count": "{transaction.payload.count}"},
			CompensateMethod: "POST",
			CompensateURL:    baseURL + "/inventory/release",
			CompensatePayload: map[string]any{
				"sku": "{transaction.payload.sku}",
			},
			MaxRetry: compensateMaxRetry,
		}).
		AddStep(saga.Step{
			Name:             "支付扣款",
			Type:             saga.StepTypeSync,
			ActionMethod:     "POST",
			ActionURL:        baseURL + "/payments/charge",
			ActionPayload:    map[string]any{"sku": "{transaction.payload.sku}", "count": "{transaction.payload.count}"},
			CompensateMethod: "POST",
			CompensateURL:    baseURL + "/payments/refund",
		}).
		Build()
	if err != nil {
		return nil, fmt.Errorf("build failure demo saga: %w", err)
	}
	return def, nil
}

func runFailureCase(ctx context.Context, engine *saga.Engine, def *saga.SagaDefinition, errCap *errLogCapture) error {
	errCap.reset()

	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	txID, status, err := engine.SubmitAndWait(waitCtx, def)
	if err == nil {
		return fmt.Errorf("expected payment step to fail, but tx %s succeeded", txID)
	}
	if !errors.Is(err, saga.ErrTransactionFailed) {
		return fmt.Errorf("unexpected error for tx %s: %w", txID, err)
	}

	fmt.Printf("\n已捕获到子事务失败。txID=%s\n", txID)
	printFailureDetail(status, err, errCap.entries())
	return nil
}

// compensationErrPrefix 是 executor 写入补偿失败步骤 LastError 的前缀（见 saga/executor.go）。
const compensationErrPrefix = "compensation failed after"

func isCompensationFailure(st *saga.StepStatusView) bool {
	return st.Status == "failed" && strings.HasPrefix(st.LastError, compensationErrPrefix)
}

func printFailureDetail(status *saga.TransactionStatus, err error, errLogs []string) {
	fmt.Println("[事务级] SubmitAndWait 返回值:")
	fmt.Printf("    err           = %v\n", err)
	fmt.Printf("    status.Status = %s\n", status.Status)
	fmt.Printf("    status.LastError = %q\n", status.LastError)

	fmt.Println("[引擎错误日志] 本场景运行期间 saga 输出的 error 级日志:")
	if len(errLogs) == 0 {
		fmt.Println("    （无 error 级日志 —— 正向步骤失败不会打 error 日志，只有补偿失败才会）")
	}
	for _, line := range errLogs {
		fmt.Printf("    %s\n", line)
	}

	fmt.Println("[步骤级] 遍历 status.Steps:")
	for i := range status.Steps {
		st := &status.Steps[i]
		mark := ""
		switch {
		case isCompensationFailure(st):
			mark = "  <- 补偿失败"
		case st.Status == "failed":
			mark = "  <- 正向失败（触发补偿的元凶）"
		case st.Status == "compensated":
			mark = "  <- 补偿成功"
		}
		fmt.Printf("    step[%d] %-6s => %s%s\n", st.Index, st.Name, st.Status, mark)
		if st.LastError != "" {
			fmt.Printf("        LastError = %s\n", st.LastError)
		}
	}

	fmt.Println("[结论] 两类错误的定位方式:")
	forwardFailed := make([]*saga.StepStatusView, 0)
	compensateFailed := make([]*saga.StepStatusView, 0)
	for i := range status.Steps {
		st := &status.Steps[i]
		if isCompensationFailure(st) {
			compensateFailed = append(compensateFailed, st)
		} else if st.Status == "failed" {
			forwardFailed = append(forwardFailed, st)
		}
	}
	if len(forwardFailed) == 0 {
		fmt.Println("    正向失败步骤: 无")
	}
	for _, st := range forwardFailed {
		fmt.Printf("    正向失败步骤: step[%d] %s\n        原因 = %s\n", st.Index, st.Name, st.LastError)
	}
	if len(compensateFailed) == 0 {
		fmt.Println("    补偿失败步骤: 无（补偿全部成功）")
	}
	for _, st := range compensateFailed {
		fmt.Printf("    补偿失败步骤: step[%d] %s（需人工介入）\n        原因 = %s\n", st.Index, st.Name, st.LastError)
	}
}

func waitByQuery(ctx context.Context, engine *saga.Engine, txID string, interval time.Duration) (*saga.TransactionStatus, error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastSummary := ""
	for {
		status, err := engine.Query(ctx, txID)
		if err != nil {
			return nil, err
		}

		summary := fmt.Sprintf("  polled status: %s (current_step=%d)", status.Status, status.CurrentStep)
		if summary != lastSummary {
			fmt.Println(summary)
			lastSummary = summary
		}

		if isTerminalStatus(status.Status) {
			return status, nil
		}

		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-ticker.C:
		}
	}
}

func isTerminalStatus(status string) bool {
	return status == "succeeded" || status == "failed"
}

func printSteps(status *saga.TransactionStatus) {
	for _, step := range status.Steps {
		fmt.Printf("  step[%d] %s => %s\n", step.Index, step.Name, step.Status)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// errLogCapture 包裹 logger.Logger：所有日志照常输出到原 logger，
// 同时把 error 级日志收集到共享 sink，供 demo 在场景结束后集中展示。
type errLogCapture struct {
	logger.Logger
	sink *errLogSink
}

type errLogSink struct {
	mu    sync.Mutex
	lines []string
}

func newErrLogCapture(base logger.Logger) *errLogCapture {
	return &errLogCapture{Logger: base, sink: &errLogSink{}}
}

func (l *errLogCapture) reset()            { l.sink.reset() }
func (l *errLogCapture) entries() []string { return l.sink.entries() }

// saga 内部会对注入的 logger 调用 With 附加 component 字段（见 saga/logging.go），
// 因此 With/WithGroup/WithContext 都要返回仍挂在同一 sink 上的子 logger。
func (l *errLogCapture) With(args ...any) logger.Logger {
	return &errLogCapture{Logger: l.Logger.With(args...), sink: l.sink}
}

func (l *errLogCapture) WithGroup(name string) logger.Logger {
	return &errLogCapture{Logger: l.Logger.WithGroup(name), sink: l.sink}
}

func (l *errLogCapture) WithContext(ctx context.Context) logger.Logger {
	return &errLogCapture{Logger: l.Logger.WithContext(ctx), sink: l.sink}
}

func (l *errLogCapture) Error(msg string, args ...any) {
	l.sink.add(msg, args)
	l.Logger.Error(msg, args...)
}

func (l *errLogCapture) ErrorContext(ctx context.Context, msg string, args ...any) {
	l.sink.add(msg, args)
	l.Logger.ErrorContext(ctx, msg, args...)
}

func (s *errLogSink) add(msg string, args []any) {
	s.mu.Lock()
	s.lines = append(s.lines, fmt.Sprintf("[error] %s  %s", msg, formatLogArgs(args)))
	s.mu.Unlock()
}

func (s *errLogSink) reset() {
	s.mu.Lock()
	s.lines = nil
	s.mu.Unlock()
}

func (s *errLogSink) entries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lines...)
}

// formatLogArgs 把 logger 的交替 key-value / slog.Attr 参数渲染成 "k=v" 形式。
func formatLogArgs(args []any) string {
	parts := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if attr, ok := args[i].(slog.Attr); ok {
			parts = append(parts, fmt.Sprintf("%s=%v", attr.Key, attr.Value))
			continue
		}
		if i+1 < len(args) {
			parts = append(parts, fmt.Sprintf("%v=%v", args[i], args[i+1]))
			i++
			continue
		}
		parts = append(parts, fmt.Sprintf("%v", args[i]))
	}
	return strings.Join(parts, " ")
}
