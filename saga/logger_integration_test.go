package saga

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jinleili-zz/nsp-platform/logger"
)

func captureSagaLogOutput(t *testing.T, fn func()) string {
	t.Helper()

	tmpFile, err := os.CreateTemp("", "saga_logger_*.log")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	oldStdout, err := syscall.Dup(int(os.Stdout.Fd()))
	if err != nil {
		tmpFile.Close()
		t.Fatalf("failed to dup stdout: %v", err)
	}
	defer func() {
		syscall.Dup2(oldStdout, int(os.Stdout.Fd()))
		syscall.Close(oldStdout)
	}()

	if err := syscall.Dup2(int(tmpFile.Fd()), int(os.Stdout.Fd())); err != nil {
		tmpFile.Close()
		t.Fatalf("failed to redirect stdout: %v", err)
	}

	fn()

	tmpFile.Close()

	content, err := os.ReadFile(tmpPath)
	if err != nil {
		t.Fatalf("failed to read captured log output: %v", err)
	}
	return string(content)
}

func initSagaTestLogger(t *testing.T) {
	t.Helper()

	if err := logger.Init(&logger.Config{
		Level:        logger.LevelDebug,
		Format:       logger.FormatJSON,
		ServiceName:  "saga-test",
		OutputPaths:  []string{"stdout"},
		EnableCaller: false,
	}); err != nil {
		t.Fatalf("logger.Init() error = %v", err)
	}
	t.Cleanup(func() {
		_ = logger.Sync()
	})
}

type retryErrorStore struct {
	*regressionStore
}

func (s *retryErrorStore) IncrementStepRetry(ctx context.Context, stepID string) error {
	return errors.New("retry store unavailable")
}

func TestCoordinatorSubmitLogsWithDefaultGlobalFallback(t *testing.T) {
	initSagaTestLogger(t)

	coordinator := NewCoordinator(newRegressionStore(), nil, nil, &CoordinatorConfig{
		InstanceID: "coord-1",
	})
	coordinator.taskQueue = make(chan string, 1)
	coordinator.taskQueue <- "busy"

	output := captureSagaLogOutput(t, func() {
		if got := coordinator.Submit("tx-overflow"); got {
			t.Fatal("Submit() = true, want false when queue is full")
		}
		_ = logger.Sync()
	})

	for _, want := range []string{
		`"component":"saga"`,
		`"tx_id":"tx-overflow"`,
		`"instance_id":"coord-1"`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected output to contain %s, got %s", want, output)
		}
	}
}

func TestExecutorUsesInjectedLoggerForRuntimeErrors(t *testing.T) {
	initSagaTestLogger(t)

	executor := NewExecutor(&retryErrorStore{regressionStore: newRegressionStore()}, &ExecutorConfig{
		HTTPTimeout: time.Second,
		Logger:      logger.GetLogger().With("custom_logger", "executor"),
	}, nil)

	ctx := logger.ContextWithTraceID(context.Background(), "trace-exec")
	ctx = logger.ContextWithSpanID(ctx, "span-exec")
	step := &Step{
		ID:       "step-1",
		Name:     "charge",
		Status:   StepStatusRunning,
		MaxRetry: 1,
	}

	output := captureSagaLogOutput(t, func() {
		_ = executor.handleHTTPError(ctx, step, errors.New("boom"))
		_ = logger.Sync()
	})

	for _, want := range []string{
		`"custom_logger":"executor"`,
		`"step_id":"step-1"`,
		`"step_name":"charge"`,
		`"trace_id":"trace-exec"`,
		`"span_id":"span-exec"`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected output to contain %s, got %s", want, output)
		}
	}
}

func TestPollerRehydratesTraceContextForBackgroundLogs(t *testing.T) {
	initSagaTestLogger(t)

	store := newRegressionStore()
	tx := &Transaction{
		ID:     "tx-poll",
		Status: TxStatusRunning,
		Payload: map[string]any{
			"_trace_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"_span_id":  "bbbbbbbbbbbbbbbb",
		},
	}
	step := &Step{
		ID:            "step-poll",
		TransactionID: tx.ID,
		Name:          "device-status",
		Status:        StepStatusPolling,
		PollURL:       "http://unit.test/poll",
		PollMethod:    "GET",
	}
	store.put(tx, step)

	executor := NewExecutor(store, &ExecutorConfig{
		HTTPTimeout: time.Second,
		Logger:      logger.GetLogger().With("custom_logger", "executor"),
	}, nil)
	executor.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network down")
	})}

	poller := NewPoller(store, executor, &PollerConfig{
		InstanceID: "poller-1",
		Logger:     logger.GetLogger().With("custom_logger", "poller"),
	})

	output := captureSagaLogOutput(t, func() {
		poller.processPollTask(context.Background(), &PollTask{
			StepID:        step.ID,
			TransactionID: tx.ID,
		})
		_ = logger.Sync()
	})

	for _, want := range []string{
		`"custom_logger":"poller"`,
		`"tx_id":"tx-poll"`,
		`"step_id":"step-poll"`,
		`"step_name":"device-status"`,
		`"trace_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`,
		`"span_id":"`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected output to contain %s, got %s", want, output)
		}
	}
}

type leaseLogStore struct {
	*regressionStore
	loaded chan struct{}
}

func (s *leaseLogStore) runnableIDs(context.Context, int, bool) ([]string, error) {
	return nil, errors.New("discovery failed")
}

func (s *leaseLogStore) GetSteps(ctx context.Context, id string) ([]*Step, error) {
	close(s.loaded)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *leaseLogStore) renew(ctx context.Context, id, owner string, duration time.Duration) (bool, error) {
	select {
	case <-s.loaded:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (s *leaseLogStore) ReleaseTransaction(context.Context, string, string) error {
	return errors.New("release failed")
}

func TestCoordinatorDiscoveryAndLeaseLogFields(t *testing.T) {
	initSagaTestLogger(t)
	s := &leaseLogStore{newRegressionStore(), make(chan struct{})}
	s.put(&Transaction{ID: "lease-tx", Status: TxStatusRunning, Payload: map[string]any{"_trace_id": "lease-trace"}})
	c := NewCoordinator(s, nil, nil, &CoordinatorConfig{InstanceID: "coord-test", LeaseDuration: 150 * time.Millisecond})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	output := captureSagaLogOutput(t, func() {
		c.discover(ctx, false)
		c.driveTransaction(ctx, "lease-tx")
	})
	for _, message := range []string{"failed to discover transactions", "transaction lease renewal failed", "failed to release transaction"} {
		var line string
		for _, entry := range strings.Split(output, "\n") {
			if strings.Contains(entry, message) {
				line = entry
				break
			}
		}
		if !strings.Contains(line, `"instance_id":"coord-test"`) {
			t.Fatalf("missing instance for %q in %s", message, output)
		}
		if message != "failed to discover transactions" && (!strings.Contains(line, `"tx_id":"lease-tx"`) ||
			!strings.Contains(line, `"trace_id":"lease-trace"`) || !strings.Contains(line, `"span_id":"`)) {
			t.Fatalf("missing transaction context: %s", line)
		}
	}
}

type pollDeleteErrorStore struct{ *regressionStore }

func (s *pollDeleteErrorStore) DeletePollTask(context.Context, string) error {
	return errors.New("delete failed")
}

func TestPollerLogsIDsWhenStepIsMissing(t *testing.T) {
	initSagaTestLogger(t)
	p := NewPoller(&pollDeleteErrorStore{newRegressionStore()}, nil, nil)
	output := captureSagaLogOutput(t, func() {
		p.processPollTask(t.Context(), &PollTask{TransactionID: "tx-gone", StepID: "step-gone"})
	})
	for _, want := range []string{"failed to delete obsolete poll task", `"tx_id":"tx-gone"`, `"step_id":"step-gone"`} {
		if !strings.Contains(output, want) {
			t.Fatalf("missing %s in %s", want, output)
		}
	}
}
