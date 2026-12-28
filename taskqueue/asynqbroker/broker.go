package asynqbroker

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
)

// Broker implements taskqueue.Broker using asynq.
type Broker struct {
	client          *asynq.Client
	log             logger.Logger
	defaultTimeout  time.Duration
	defaultMaxRetry *int
}

// NewBroker creates an asynq-backed Broker.
func NewBroker(opt asynq.RedisConnOpt) *Broker {
	return NewBrokerWithConfig(opt, BrokerConfig{})
}

// NewBrokerWithConfig creates an asynq-backed Broker with publisher and task defaults.
func NewBrokerWithConfig(opt asynq.RedisConnOpt, cfg BrokerConfig) *Broker {
	return &Broker{
		client:          asynq.NewClient(withDialPolicy(opt, cfg)),
		log:             resolveRuntimeLogger(cfg.Logger),
		defaultTimeout:  cfg.DefaultTimeout,
		defaultMaxRetry: cfg.DefaultMaxRetry,
	}
}

// Publish sends a task to the asynq queue.
func (b *Broker) Publish(ctx context.Context, task *taskqueue.Task) (*taskqueue.TaskInfo, error) {
	wrappedPayload := wrapWithTrace(ctx, task.Payload, task.Reply, task.Metadata)
	asynqTask := asynq.NewTask(task.Type, wrappedPayload)

	opts := make([]asynq.Option, 0, 4)
	if task.Queue != "" {
		opts = append(opts, asynq.Queue(task.Queue))
	}
	if timeout := resolveTimeout(task.Timeout, b.defaultTimeout); timeout > 0 {
		effective, rounded := normalizeTimeout(timeout)
		if rounded {
			b.log.WarnContext(ctx, "task timeout rounded up to whole seconds",
				logger.FieldTaskType, task.Type,
				logger.FieldQueue, task.Queue,
				"original", timeout.String(),
				"effective", effective.String(),
			)
		}
		opts = append(opts, asynq.Timeout(effective))
	}
	if maxRetry := resolveMaxRetry(task.MaxRetry, b.defaultMaxRetry); maxRetry != nil {
		n := *maxRetry
		if n < 0 {
			n = 0
		}
		opts = append(opts, asynq.MaxRetry(n))
	}

	info, err := b.client.EnqueueContext(ctx, asynqTask, opts...)
	if err != nil {
		b.log.ErrorContext(ctx, "failed to enqueue task",
			logger.FieldTaskType, task.Type,
			logger.FieldQueue, task.Queue,
			logger.FieldError, err,
		)
		return nil, fmt.Errorf("asynq enqueue failed: %w", err)
	}

	return &taskqueue.TaskInfo{
		BrokerTaskID: info.ID,
		Queue:        info.Queue,
	}, nil
}

// Close closes the underlying asynq client.
func (b *Broker) Close() error {
	return b.client.Close()
}

// resolveTimeout returns the effective timeout: task-level > broker default.
func resolveTimeout(taskTimeout, brokerDefault time.Duration) time.Duration {
	if taskTimeout > 0 {
		return taskTimeout
	}
	return brokerDefault
}

// normalizeTimeout rounds a positive duration up to whole seconds because asynq
// stores Timeout in integer seconds and treats 0 seconds as "use 30m default".
// Values above the largest whole-second time.Duration are clamped to avoid
// overflowing asynq's time.Duration(msg.Timeout) * time.Second computation.
func normalizeTimeout(timeout time.Duration) (time.Duration, bool) {
	if timeout <= 0 {
		return timeout, false
	}
	const maxWholeSeconds = time.Duration(math.MaxInt64/int64(time.Second)) * time.Second
	if timeout >= maxWholeSeconds {
		if timeout > maxWholeSeconds {
			return maxWholeSeconds, true
		}
		return timeout, false
	}
	if rem := timeout % time.Second; rem != 0 {
		return timeout + (time.Second - rem), true
	}
	return timeout, false
}

// resolveMaxRetry returns the effective max retry: task-level > broker default.
func resolveMaxRetry(taskMaxRetry, brokerDefault *int) *int {
	if taskMaxRetry != nil {
		return taskMaxRetry
	}
	return brokerDefault
}
