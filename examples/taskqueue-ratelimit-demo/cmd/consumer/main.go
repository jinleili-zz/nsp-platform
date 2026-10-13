package main

import (
	"context"
	"encoding/json"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"golang.org/x/time/rate"

	ratelimitdemo "github.com/jinleili-zz/nsp-platform/examples/taskqueue-ratelimit-demo"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
	"github.com/jinleili-zz/nsp-platform/taskqueue/asynqbroker"
)

// 下游服务模拟：consumer 启动后的 warmup 窗口内"下游不可用"（所有任务被限流）；
// 窗口结束后下游恢复，但仍以 downstreamRate 做令牌桶限流。
const (
	downstreamWarmup = 8 * time.Second // 下游不可用窗口
	downstreamRate   = rate.Limit(2)   // 窗口后：2 events/sec
	downstreamBurst  = 3               // 窗口后：允许突发 3 个
	retryIn          = 500 * time.Millisecond
)

// 包级变量在程序启动时初始化，作为"consumer 启动时刻"的近似。
var (
	consumerStart     = time.Now()
	downstreamReadyAt = consumerStart.Add(downstreamWarmup)
	limiter           = rate.NewLimiter(downstreamRate, downstreamBurst)
)

func main() {
	if err := logger.Init(logger.DevelopmentConfig("taskqueue-ratelimit-consumer")); err != nil {
		panic(err)
	}
	defer logger.Sync()

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "nsp-redis.tce.com.cn:10499"
	}
	opt := asynq.RedisClusterClientOpt{
		Addrs:    []string{redisAddr},
		Username: os.Getenv("REDIS_USERNAME"),
		Password: os.Getenv("REDIS_PASSWORD"),
	}
	runtimeLog := logger.Platform().With("example", "taskqueue-ratelimit-consumer")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle graceful shutdown on signal.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		runtimeLog.Info("received shutdown signal")
		cancel()
	}()

	// ---------------------------------------------------------------
	// 限流配置：通过 NO_ISFAILURE 环境变量切换对照组。
	// 两组都使用相同的 RetryDelayFunc（从 RateLimitError 提取 retryIn），
	// 仅 IsFailure 不同，从而纯粹隔离这一个变量。
	// ---------------------------------------------------------------
	noIsFailure := os.Getenv("NO_ISFAILURE") != ""

	consumerCfg := asynqbroker.ConsumerConfig{
		Concurrency:    4,
		Queues:         map[string]int{ratelimitdemo.RateLimitQueue: 1},
		RuntimeLogger:  runtimeLog,
		RetryDelayFunc: ratelimitdemo.RetryDelay,
	}
	if noIsFailure {
		// 对照组：不配置 IsFailure —— asynq 默认把所有 error（含限流）都算作失败，
		// retried 计数会增长，达 MaxRetry 后任务被归档（丢弃）。
		runtimeLog.Info("CONTROL GROUP: IsFailure NOT configured (rate-limit errors count as failure)")
	} else {
		// 正确组：限流 error 不算失败，retried 不递增，任务不会因重试耗尽被丢弃。
		consumerCfg.IsFailure = func(err error) bool { return !ratelimitdemo.IsRateLimitError(err) }
		runtimeLog.Info("rate-limit errors do NOT count as failure (IsFailure configured)")
	}

	consumer := asynqbroker.NewConsumer(opt, consumerCfg)

	// ---------------------------------------------------------------
	// 注册 handler：warmup 窗口内或令牌不足时返回 RateLimitError，
	// 否则模拟处理并记录处理时刻（相对 consumer 启动）。
	// ---------------------------------------------------------------
	consumer.Handle(ratelimitdemo.TaskTypeJob, func(ctx context.Context, t *taskqueue.Task) error {
		var job ratelimitdemo.JobPayload
		if err := json.Unmarshal(t.Payload, &job); err != nil {
			logger.ErrorContext(ctx, "failed to parse task payload", logger.FieldError, err)
			return err
		}

		if time.Now().Before(downstreamReadyAt) || !limiter.Allow() {
			return &ratelimitdemo.RateLimitError{RetryIn: retryIn}
		}

		logger.InfoContext(ctx, "processed job",
			"seq", job.Seq,
			"elapsed", time.Since(consumerStart).Round(time.Millisecond).String(),
		)
		return nil
	})

	// ---------------------------------------------------------------
	// 启动消费（阻塞）
	// ---------------------------------------------------------------
	runtimeLog.Info("consumer started",
		logger.FieldQueue, ratelimitdemo.RateLimitQueue,
		"warmup", downstreamWarmup.String(),
		"rate_after_warmup", "2/s burst 3",
	)
	if err := consumer.Start(ctx); err != nil {
		runtimeLog.Fatal("consumer stopped with error", logger.FieldError, err)
	}
}
