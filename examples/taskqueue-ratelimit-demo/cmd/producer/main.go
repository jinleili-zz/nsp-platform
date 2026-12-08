package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/hibiken/asynq"

	ratelimitdemo "github.com/jinleili-zz/nsp-platform/examples/taskqueue-ratelimit-demo"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
	"github.com/jinleili-zz/nsp-platform/taskqueue/asynqbroker"
)

const (
	totalJobs = 12
	maxRetry  = 10
	waitFor   = 40 * time.Second // consumer warmup 8s + 处理 + 对照组归档
)

func main() {
	if err := logger.Init(logger.DevelopmentConfig("taskqueue-ratelimit-producer")); err != nil {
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
	runtimeLog := logger.Platform().With("example", "taskqueue-ratelimit-producer")

	ctx, cancel := context.WithTimeout(context.Background(), waitFor+10*time.Second)
	defer cancel()

	// ---------------------------------------------------------------
	// Broker 用于入队；Inspector 用于轮询统计。
	// 注意：producer 不读取 NO_ISFAILURE —— 差异完全由 consumer 端的 IsFailure
	// 配置决定。MaxRetry 固定为 10，对两组都相同。
	// ---------------------------------------------------------------
	broker := asynqbroker.NewBrokerWithConfig(opt, asynqbroker.BrokerConfig{Logger: runtimeLog})
	defer broker.Close()

	inspector := asynqbroker.NewInspectorWithConfig(opt, asynqbroker.InspectorConfig{Logger: runtimeLog})
	defer inspector.Close()

	// ---------------------------------------------------------------
	// 1. 一次性入队 totalJobs 个任务（warmup 窗口内它们都会被限流）
	// ---------------------------------------------------------------
	mr := maxRetry
	for seq := 1; seq <= totalJobs; seq++ {
		payload, err := json.Marshal(ratelimitdemo.JobPayload{Seq: seq})
		if err != nil {
			runtimeLog.Fatal("failed to marshal payload", logger.FieldError, err)
		}

		task := &taskqueue.Task{
			Type:     ratelimitdemo.TaskTypeJob,
			Payload:  payload,
			Queue:    ratelimitdemo.RateLimitQueue,
			MaxRetry: &mr,
		}

		info, err := broker.Publish(ctx, task)
		if err != nil {
			runtimeLog.Fatal("failed to publish job", "seq", seq, logger.FieldError, err)
		}
		logger.InfoContext(ctx, "published job", "seq", seq, "broker_task_id", info.BrokerTaskID)
	}
	runtimeLog.Info("all jobs published, waiting for processing", "total", totalJobs)

	// ---------------------------------------------------------------
	// 2. 轮询统计，直到所有任务进入终态（completed 或 archived）
	// ---------------------------------------------------------------
	deadline := time.Now().Add(waitFor)
	var stats *taskqueue.QueueStats
	for time.Now().Before(deadline) {
		s, err := inspector.GetQueueStats(ctx, ratelimitdemo.RateLimitQueue)
		if err == nil {
			stats = s
			if s.Completed+s.Failed >= totalJobs {
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}

	// ---------------------------------------------------------------
	// 3. 打印结果
	// ---------------------------------------------------------------
	fmt.Println("\n=== Rate Limit Demo Result ===")
	fmt.Printf("(本批 MaxRetry=%d；任务是否被丢弃取决于 consumer 端 IsFailure 是否配置)\n", maxRetry)
	if stats != nil {
		fmt.Printf("  completed=%d  archived(failed)=%d  retry=%d  pending=%d  scheduled=%d\n",
			stats.Completed, stats.Failed, stats.Retry, stats.Pending, stats.Scheduled)
	} else {
		fmt.Println("  (无法获取队列统计)")
	}

	printTasks(ctx, inspector, "Completed (expect retried=0 when IsFailure configured)", taskqueue.TaskStateCompleted)
	printTasks(ctx, inspector, "Archived  (expect retried=MaxRetry when IsFailure NOT configured)", taskqueue.TaskStateFailed)

	fmt.Println("\n=== Conclusion ===")
	switch {
	case stats == nil:
		fmt.Println("  超时：未能采集到统计，请确认 consumer 是否已启动。")
	case stats.Failed == 0 && stats.Completed == totalJobs:
		fmt.Printf("  全部 %d 个任务最终 completed、0 归档。\n", totalJobs)
		fmt.Println("  → IsFailure 生效：限流 error 未被计入失败，任务在窗口结束后被正常处理。")
	case stats.Failed > 0:
		fmt.Printf("  %d 个任务因重试耗尽被归档（丢弃），仅 %d 个 completed。\n", stats.Failed, stats.Completed)
		fmt.Println("  → IsFailure 未配置：限流 error 被当作失败，retried 增长至 MaxRetry 后丢失。")
	default:
		fmt.Printf("  completed=%d archived=%d，部分任务仍在处理中。\n", stats.Completed, stats.Failed)
	}
}

// printTasks 列出指定状态的任务，按完成/下次处理时间排序，展示 retried 与节奏。
func printTasks(ctx context.Context, inspector *asynqbroker.Inspector, title string, state taskqueue.TaskState) {
	result, err := inspector.ListTasks(ctx, ratelimitdemo.RateLimitQueue, state, nil)
	if err != nil {
		return
	}
	if len(result.Tasks) == 0 {
		fmt.Printf("\n--- %s: (none) ---\n", title)
		return
	}

	type item struct {
		seq       int
		retried   int
		lastErr   string
		offset    time.Duration
		timestamp time.Time
	}
	items := make([]item, 0, len(result.Tasks))
	var base time.Time
	for _, t := range result.Tasks {
		var job ratelimitdemo.JobPayload
		_ = json.Unmarshal(t.Payload, &job)

		var ts time.Time
		if t.CompletedAt != nil {
			ts = *t.CompletedAt
		}
		if !ts.IsZero() {
			if base.IsZero() || ts.Before(base) {
				base = ts
			}
		}
		lastErr := t.LastError
		if len(lastErr) > 40 {
			lastErr = lastErr[:40] + "..."
		}
		items = append(items, item{seq: job.Seq, retried: t.Retried, lastErr: lastErr, timestamp: ts})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].timestamp.Before(items[j].timestamp) })

	fmt.Printf("\n--- %s: %d ---\n", title, len(items))
	for _, it := range items {
		if it.timestamp.IsZero() {
			fmt.Printf("  seq=%-2d retried=%d/%d  err=%q\n", it.seq, it.retried, maxRetry, it.lastErr)
			continue
		}
		fmt.Printf("  seq=%-2d retried=%d/%d  completed_at_offset=%v\n",
			it.seq, it.retried, maxRetry, it.timestamp.Sub(base).Round(time.Millisecond))
	}
}
