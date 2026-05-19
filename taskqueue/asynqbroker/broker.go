package asynqbroker

import (
	"context"
	"fmt"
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

// NewBrokerWithConfig creates an asynq-backed Broker with optional runtime logger configuration.
func NewBrokerWithConfig(opt asynq.RedisConnOpt, cfg BrokerConfig) *Broker {
	return &Broker{
		client:          asynq.NewClient(opt),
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
		opts = append(opts, asynq.Timeout(timeout))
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

// resolveMaxRetry returns the effective max retry: task-level > broker default.
func resolveMaxRetry(taskMaxRetry, brokerDefault *int) *int {
	if taskMaxRetry != nil {
		return taskMaxRetry
	}
	return brokerDefault
}
