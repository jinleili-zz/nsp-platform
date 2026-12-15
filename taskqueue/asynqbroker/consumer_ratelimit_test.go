package asynqbroker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
)

type testRateLimitError struct{}

func (testRateLimitError) Error() string { return "rate limited" }

func TestConsumerRateLimitRetryBudget(t *testing.T) {
	t.Run("zero max retry archives immediately without calling IsFailure", func(t *testing.T) {
		_, opt := newMiniredis(t)
		inspector := newInspectorForTest(t, opt)
		broker := NewBroker(opt)
		t.Cleanup(func() { _ = broker.Close() })

		var handlerCalls, isFailureCalls atomic.Int32
		consumer := NewConsumer(opt, ConsumerConfig{
			Concurrency:       1,
			Queues:            map[string]int{"q": 1},
			TaskCheckInterval: MinTaskCheckInterval,
			Logger:            noopAsynqLogger{},
			IsFailure: func(err error) bool {
				isFailureCalls.Add(1)
				return false
			},
			RetryDelayFunc: func(int, error, *asynq.Task) time.Duration { return 0 },
		})
		consumer.Handle("job", func(context.Context, *taskqueue.Task) error {
			handlerCalls.Add(1)
			return testRateLimitError{}
		})

		zero := 0
		info, err := broker.Publish(context.Background(), &taskqueue.Task{
			Type:     "job",
			Payload:  []byte(`{}`),
			Queue:    "q",
			MaxRetry: &zero,
		})
		if err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		stop := startTestConsumer(t, opt, consumer, inspector)
		defer stop()

		detail := waitForTaskState(t, inspector, "q", info.BrokerTaskID, taskqueue.TaskStateFailed)
		if detail.Retried != 0 || detail.MaxRetry != 0 {
			t.Fatalf("Retried/MaxRetry = %d/%d, want 0/0", detail.Retried, detail.MaxRetry)
		}
		if handlerCalls.Load() != 1 {
			t.Fatalf("handler calls = %d, want 1", handlerCalls.Load())
		}
		if isFailureCalls.Load() != 0 {
			t.Fatalf("IsFailure calls = %d, want 0 when retry budget is zero", isFailureCalls.Load())
		}
	})

	t.Run("rate limit preserves remaining budget until normal failures exhaust it", func(t *testing.T) {
		_, opt := newMiniredis(t)
		inspector := newInspectorForTest(t, opt)
		broker := NewBroker(opt)
		t.Cleanup(func() { _ = broker.Close() })

		// Attempts 1,2: rate-limited with budget remaining (Retried stays 0).
		// Attempt 3: normal failure (Retried -> 1).
		// Attempt 4: rate-limited with budget remaining (Retried stays 1).
		// Attempt 5: normal failure (Retried -> 2, budget exhausted).
		// Attempt 6 (final retry): rate-limited with zero budget left -> archived without IsFailure.
		script := []error{
			testRateLimitError{},
			testRateLimitError{},
			errors.New("downstream failure"),
			testRateLimitError{},
			errors.New("downstream failure"),
			testRateLimitError{},
		}
		var handlerCalls, isFailureCalls atomic.Int32
		consumer := NewConsumer(opt, ConsumerConfig{
			Concurrency:       1,
			Queues:            map[string]int{"q": 1},
			TaskCheckInterval: MinTaskCheckInterval,
			Logger:            noopAsynqLogger{},
			IsFailure: func(err error) bool {
				isFailureCalls.Add(1)
				var rle testRateLimitError
				return !errors.As(err, &rle)
			},
			RetryDelayFunc: func(int, error, *asynq.Task) time.Duration { return 0 },
		})
		consumer.Handle("job", func(context.Context, *taskqueue.Task) error {
			n := int(handlerCalls.Add(1)) - 1
			if n >= len(script) {
				return errors.New("unexpected extra attempt")
			}
			return script[n]
		})

		maxRetry := 2
		info, err := broker.Publish(context.Background(), &taskqueue.Task{
			Type:     "job",
			Payload:  []byte(`{}`),
			Queue:    "q",
			MaxRetry: &maxRetry,
		})
		if err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		stop := startTestConsumer(t, opt, consumer, inspector)
		defer stop()

		var detail *taskqueue.TaskDetail
		waitForTimeout(t, 10*time.Second, "task to exhaust retry budget", func() (bool, error) {
			got, err := inspector.GetTaskInfo(context.Background(), "q", info.BrokerTaskID)
			if err != nil || got.State != taskqueue.TaskStateFailed {
				return false, err
			}
			detail = got
			return true, nil
		})
		if detail.Retried != 2 || detail.MaxRetry != 2 {
			t.Fatalf("Retried/MaxRetry = %d/%d, want 2/2", detail.Retried, detail.MaxRetry)
		}
		if handlerCalls.Load() != int32(len(script)) {
			t.Fatalf("handler calls = %d, want %d", handlerCalls.Load(), len(script))
		}
		if isFailureCalls.Load() != 5 {
			t.Fatalf("IsFailure calls = %d, want 5 (not called on final exhausted attempt)", isFailureCalls.Load())
		}
	})

	t.Run("rate limit with remaining budget recovers without archiving", func(t *testing.T) {
		_, opt := newMiniredis(t)
		inspector := newInspectorForTest(t, opt)
		broker := NewBroker(opt)
		t.Cleanup(func() { _ = broker.Close() })

		var handlerCalls, isFailureCalls atomic.Int32
		consumer := NewConsumer(opt, ConsumerConfig{
			Concurrency:       1,
			Queues:            map[string]int{"q": 1},
			TaskCheckInterval: MinTaskCheckInterval,
			Logger:            noopAsynqLogger{},
			IsFailure: func(err error) bool {
				isFailureCalls.Add(1)
				var rle testRateLimitError
				return !errors.As(err, &rle)
			},
			RetryDelayFunc: func(int, error, *asynq.Task) time.Duration { return 0 },
		})
		consumer.Handle("job", func(context.Context, *taskqueue.Task) error {
			if handlerCalls.Add(1) <= 3 {
				return testRateLimitError{}
			}
			return nil
		})

		maxRetry := 2
		info, err := broker.Publish(context.Background(), &taskqueue.Task{
			Type:     "job",
			Payload:  []byte(`{}`),
			Queue:    "q",
			MaxRetry: &maxRetry,
		})
		if err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		stop := startTestConsumer(t, opt, consumer, inspector)
		defer stop()

		waitFor(t, "task to succeed without consuming retry budget", func() (bool, error) {
			stats, err := inspector.GetQueueStats(context.Background(), "q")
			if err != nil {
				return false, err
			}
			if stats.Failed != 0 || stats.Pending != 0 || stats.Retry != 0 || stats.Active != 0 || stats.Scheduled != 0 {
				return false, nil
			}
			return handlerCalls.Load() == 4, nil
		})
		if isFailureCalls.Load() != 3 {
			t.Fatalf("IsFailure calls = %d, want 3", isFailureCalls.Load())
		}
		if detail, err := inspector.GetTaskInfo(context.Background(), "q", info.BrokerTaskID); err == nil {
			if detail.Retried != 0 {
				t.Fatalf("Retried = %d, want 0 for rate-limited attempts", detail.Retried)
			}
		}
	})
}

func startTestConsumer(t *testing.T, opt asynq.RedisConnOpt, consumer *Consumer, inspector *Inspector) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- consumer.Start(ctx) }()
	waitForWorkers(t, inspector, 1)

	// asynq's built-in forwarder polls scheduled/retry queues every 5s by default.
	// Run the same native RunAllRetryTasks operation on a short test ticker so
	// multi-attempt retry tests finish quickly without changing retry semantics.
	rawInspector := asynq.NewInspector(opt)
	forwardStop := make(chan struct{})
	forwardDone := make(chan struct{})
	go func() {
		defer close(forwardDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-forwardStop:
				return
			case <-ticker.C:
				_, _ = rawInspector.RunAllRetryTasks("q")
			}
		}
	}()

	var stopped atomic.Bool
	return func() {
		if stopped.Swap(true) {
			return
		}
		close(forwardStop)
		<-forwardDone
		_ = rawInspector.Close()
		_ = consumer.Stop()
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("consumer.Start() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for consumer shutdown")
		}
	}
}
