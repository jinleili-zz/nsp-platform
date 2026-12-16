package asynqbroker

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
)

func TestNormalizeTimeout(t *testing.T) {
	const maxWholeSeconds = time.Duration(math.MaxInt64/int64(time.Second)) * time.Second

	tests := []struct {
		name        string
		input       time.Duration
		want        time.Duration
		wantRounded bool
	}{
		{name: "zero stays zero", input: 0, want: 0},
		{name: "negative stays negative", input: -time.Second, want: -time.Second},
		{name: "sub-second rounds up to 1s", input: 500 * time.Millisecond, want: time.Second, wantRounded: true},
		{name: "1ns rounds up to 1s", input: time.Nanosecond, want: time.Second, wantRounded: true},
		{name: "exact second unchanged", input: time.Second, want: time.Second},
		{name: "1.5s rounds up to 2s", input: 1500 * time.Millisecond, want: 2 * time.Second, wantRounded: true},
		{name: "max whole seconds unchanged", input: maxWholeSeconds, want: maxWholeSeconds},
		{name: "max whole seconds plus 1ns clamps", input: maxWholeSeconds + time.Nanosecond, want: maxWholeSeconds, wantRounded: true},
		{name: "max duration clamps without overflow", input: time.Duration(math.MaxInt64), want: maxWholeSeconds, wantRounded: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, rounded := normalizeTimeout(tt.input)
			if got != tt.want || rounded != tt.wantRounded {
				t.Fatalf("normalizeTimeout(%v) = (%v, %v), want (%v, %v)", tt.input, got, rounded, tt.want, tt.wantRounded)
			}
			if got > 0 {
				secs := int64(got.Seconds())
				if back := time.Duration(secs) * time.Second; back <= 0 || back > got {
					t.Fatalf("asynq duration round-trip overflowed: secs=%d back=%v", secs, back)
				}
			}
		})
	}
}

func TestBrokerPublishTimeoutRoundingAndWarn(t *testing.T) {
	initAsynqbrokerTestLogger(t)

	tests := []struct {
		name        string
		brokerDef   time.Duration
		taskTimeout time.Duration
		wantTimeout time.Duration
		wantWarn    bool
	}{
		{name: "zero inherits asynq default", wantTimeout: 30 * time.Minute},
		{name: "500ms rounds up to 1s with warn", taskTimeout: 500 * time.Millisecond, wantTimeout: time.Second, wantWarn: true},
		{name: "1s exact no warn", taskTimeout: time.Second, wantTimeout: time.Second},
		{name: "1.5s rounds up to 2s with warn", taskTimeout: 1500 * time.Millisecond, wantTimeout: 2 * time.Second, wantWarn: true},
		{name: "task zero inherits broker sub-second default", brokerDef: 1500 * time.Millisecond, wantTimeout: 2 * time.Second, wantWarn: true},
		{name: "task sub-second overrides broker default", brokerDef: 3 * time.Second, taskTimeout: 500 * time.Millisecond, wantTimeout: time.Second, wantWarn: true},
		{name: "task exact second overrides broker sub-second default", brokerDef: 500 * time.Millisecond, taskTimeout: 3 * time.Second, wantTimeout: 3 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, opt := newMiniredis(t)
			rawInspector := asynq.NewInspector(opt)
			t.Cleanup(func() { _ = rawInspector.Close() })

			var broker *Broker
			var info *taskqueue.TaskInfo
			output := captureAsynqbrokerLogOutput(t, func() {
				broker = NewBrokerWithConfig(opt, BrokerConfig{
					DefaultTimeout: tt.brokerDef,
					Logger:         logger.GetLogger().With("test_case", tt.name),
				})
				defer func() { _ = broker.Close() }()

				var err error
				info, err = broker.Publish(context.Background(), &taskqueue.Task{
					Type:    "job",
					Payload: []byte(`{}`),
					Queue:   "q",
					Timeout: tt.taskTimeout,
				})
				if err != nil {
					t.Fatalf("Publish() error = %v", err)
				}
				_ = logger.Sync()
			})

			waitFor(t, "raw task info", func() (bool, error) {
				ti, err := rawInspector.GetTaskInfo("q", info.BrokerTaskID)
				if err != nil {
					return false, nil
				}
				if ti.Timeout != tt.wantTimeout {
					t.Fatalf("stored Timeout = %v, want %v", ti.Timeout, tt.wantTimeout)
				}
				return true, nil
			})

			const warnMsg = "task timeout rounded up to whole seconds"
			if tt.wantWarn {
				for _, want := range []string{
					`"message":"` + warnMsg + `"`,
					`"original":"` + resolveTimeout(tt.taskTimeout, tt.brokerDef).String() + `"`,
					`"effective":"` + tt.wantTimeout.String() + `"`,
				} {
					if !strings.Contains(output, want) {
						t.Fatalf("expected warning output to contain %s, got %s", want, output)
					}
				}
			} else if strings.Contains(output, warnMsg) {
				t.Fatalf("unexpected rounding warning in output: %s", output)
			}
		})
	}
}

func TestConsumerActualDeadlineWithRoundedTimeout(t *testing.T) {
	_, opt := newMiniredis(t)
	broker := NewBrokerWithConfig(opt, BrokerConfig{DefaultTimeout: 1500 * time.Millisecond})
	t.Cleanup(func() { _ = broker.Close() })
	inspector := newInspectorForTest(t, opt)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	consumer := NewConsumer(opt, ConsumerConfig{
		Concurrency: 1,
		Queues:      map[string]int{"q": 1},
		Logger:      noopAsynqLogger{},
	})

	type deadlineResult struct {
		remaining time.Duration
		hasLimit  bool
	}
	results := make(chan deadlineResult, 2)
	consumer.Handle("job", func(ctx context.Context, task *taskqueue.Task) error {
		d, ok := ctx.Deadline()
		results <- deadlineResult{remaining: time.Until(d), hasLimit: ok}
		return nil
	})

	startErr := make(chan error, 1)
	go func() { startErr <- consumer.Start(ctx) }()
	waitForWorkers(t, inspector, 1)
	defer func() {
		_ = consumer.Stop()
		cancel()
		<-startErr
	}()

	cases := []struct {
		name      string
		timeout   time.Duration
		wantLower time.Duration
		wantUpper time.Duration
	}{
		{name: "500ms task rounds up to 1s", timeout: 500 * time.Millisecond, wantLower: 100 * time.Millisecond, wantUpper: 1100 * time.Millisecond},
		{name: "1.5s task rounds up to 2s", timeout: 1500 * time.Millisecond, wantLower: 1100 * time.Millisecond, wantUpper: 2100 * time.Millisecond},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := broker.Publish(context.Background(), &taskqueue.Task{
				Type:    "job",
				Payload: []byte(`{}`),
				Queue:   "q",
				Timeout: tc.timeout,
			}); err != nil {
				t.Fatalf("Publish() error = %v", err)
			}

			select {
			case got := <-results:
				if !got.hasLimit {
					t.Fatal("expected handler context to have a deadline")
				}
				if got.remaining < tc.wantLower || got.remaining > tc.wantUpper {
					t.Fatalf("handler deadline remaining = %v, want in [%v, %v]", got.remaining, tc.wantLower, tc.wantUpper)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for handler")
			}
		})
	}

	t.Run("zero task timeout inherits broker default rounded to 2s", func(t *testing.T) {
		if _, err := broker.Publish(context.Background(), &taskqueue.Task{
			Type:    "job",
			Payload: []byte(`{}`),
			Queue:   "q",
		}); err != nil {
			t.Fatalf("Publish() error = %v", err)
		}

		select {
		case got := <-results:
			if !got.hasLimit || got.remaining < 1100*time.Millisecond || got.remaining > 2100*time.Millisecond {
				t.Fatalf("handler deadline remaining = %v (hasLimit=%v), want in [1.1s, 2.1s]", got.remaining, got.hasLimit)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for handler")
		}
	})
}
