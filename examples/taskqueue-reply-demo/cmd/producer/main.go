package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"

	replydemo "github.com/jinleili-zz/nsp-platform/examples/taskqueue-reply-demo"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
	"github.com/jinleili-zz/nsp-platform/taskqueue/asynqbroker"
)

func main() {
	if err := logger.Init(logger.DevelopmentConfig("taskqueue-reply-producer")); err != nil {
		panic(err)
	}
	defer logger.Sync()

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	opt := asynq.RedisClientOpt{Addr: redisAddr}
	runtimeLog := logger.Platform().With("example", "taskqueue-reply-producer")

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
	// 1. Initialize Broker for sending tasks
	// ---------------------------------------------------------------
	defaultMaxRetry := 3
	broker := asynqbroker.NewBrokerWithConfig(opt, asynqbroker.BrokerConfig{
		Logger:          runtimeLog,
		DefaultTimeout:  30 * time.Second,
		DefaultMaxRetry: &defaultMaxRetry,
	})
	defer broker.Close()

	// ---------------------------------------------------------------
	// 2. Set up reply tracking: map task_id -> result
	// ---------------------------------------------------------------
	type pendingItem struct {
		task   *replydemo.CalcTask
		result *replydemo.CalcResult
	}
	var (
		mu      sync.Mutex
		pending = make(map[string]*pendingItem)
		wg      sync.WaitGroup
	)

	// ---------------------------------------------------------------
	// 3. Create reply consumer to listen on the response queue
	// ---------------------------------------------------------------
	replyConsumer := asynqbroker.NewConsumer(opt, asynqbroker.ConsumerConfig{
		Concurrency: 1,
		Queues: map[string]int{
			replydemo.CalcResponseQueue: 1,
		},
		RuntimeLogger: runtimeLog,
	})

	replyConsumer.Handle(replydemo.TaskTypeCalcReply, func(ctx context.Context, t *taskqueue.Task) error {
		var result replydemo.CalcResult
		if err := json.Unmarshal(t.Payload, &result); err != nil {
			return err
		}

		mu.Lock()
		if item, ok := pending[result.TaskID]; ok {
			item.result = &result
			mu.Unlock()
			logger.InfoContext(ctx, "received reply",
				logger.FieldTaskID, result.TaskID,
				"result", result.Result,
			)
			wg.Done()
		} else {
			mu.Unlock()
			logger.WarnContext(ctx, "ignored unknown reply task",
				logger.FieldTaskID, result.TaskID,
			)
		}
		return nil
	})

	go func() {
		if err := replyConsumer.Start(ctx); err != nil {
			runtimeLog.Error("reply consumer stopped", logger.FieldError, err)
		}
	}()

	// Give the reply consumer a moment to connect.
	time.Sleep(500 * time.Millisecond)

	// ---------------------------------------------------------------
	// 4. Send multiple calculation tasks (add, subtract, multiply)
	// ---------------------------------------------------------------
	tasks := []*replydemo.CalcTask{
		{Operation: "add", Operands: []float64{10, 20}},
		{Operation: "subtract", Operands: []float64{100, 35}},
		{Operation: "multiply", Operands: []float64{7, 8}}, // uses per-task timeout override below
	}

	for _, ct := range tasks {
		ct.TaskID = uuid.New().String()

		payload, err := json.Marshal(ct)
		if err != nil {
			runtimeLog.Fatal("failed to marshal task", logger.FieldError, err)
		}

		task := &taskqueue.Task{
			Type:    replydemo.TaskTypeCalc,
			Payload: payload,
			Queue:   replydemo.CalcRequestQueue,
			Reply:   &taskqueue.ReplySpec{Queue: replydemo.CalcResponseQueue},
		}
		// Demonstrate per-task timeout override for the multiply operation.
		if ct.Operation == "multiply" {
			task.Timeout = 10 * time.Second
			noRetry := 0
			task.MaxRetry = &noRetry
		}

		// Register in pending map and increment WaitGroup before Publish
		// to prevent race if the reply arrives before we finish setup.
		wg.Add(1)
		mu.Lock()
		pending[ct.TaskID] = &pendingItem{task: ct}
		mu.Unlock()

		info, err := broker.Publish(ctx, task)
		if err != nil {
			mu.Lock()
			delete(pending, ct.TaskID)
			mu.Unlock()
			wg.Done()
			runtimeLog.Fatal("failed to publish task", logger.FieldError, err)
		}

		logger.InfoContext(ctx, "published calculation task",
			logger.FieldTaskID, ct.TaskID,
			"operation", ct.Operation,
			"operands", ct.Operands,
			"broker_task_id", info.BrokerTaskID,
		)
	}

	// ---------------------------------------------------------------
	// 5. Wait for all replies with timeout
	// ---------------------------------------------------------------
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		runtimeLog.Info("all replies received")
	case <-time.After(10 * time.Second):
		runtimeLog.Warn("timeout waiting for replies")
	}

	// ---------------------------------------------------------------
	// 6. Print results summary
	// ---------------------------------------------------------------
	fmt.Println("\n=== Results Summary ===")
	mu.Lock()
	for _, item := range pending {
		if item.result != nil {
			fmt.Printf("  %v %s = %.2f  (task_id=%s)\n",
				item.task.Operands, item.task.Operation,
				item.result.Result, item.task.TaskID[:8])
		} else {
			fmt.Printf("  %v %s = TIMEOUT  (task_id=%s)\n",
				item.task.Operands, item.task.Operation, item.task.TaskID[:8])
		}
	}
	mu.Unlock()

	// ---------------------------------------------------------------
	// 7. Inspector demo: Queues, GetQueueStats, ListTasks
	// ---------------------------------------------------------------
	inspector := asynqbroker.NewInspectorWithConfig(opt, asynqbroker.InspectorConfig{Logger: runtimeLog})
	defer inspector.Close()

	fmt.Println("\n=== Inspector: Queues ===")
	queues, err := inspector.Queues(ctx)
	if err != nil {
		runtimeLog.Error("failed to list queues", logger.FieldError, err)
	} else {
		for _, q := range queues {
			fmt.Printf("  %s\n", q)
		}
	}

	fmt.Println("\n=== Inspector: Queue Stats ===")
	for _, q := range []string{replydemo.CalcRequestQueue, replydemo.CalcResponseQueue} {
		stats, err := inspector.GetQueueStats(ctx, q)
		if err != nil {
			fmt.Printf("  %s: (not found)\n", q)
			continue
		}
		fmt.Printf("  %s: pending=%d active=%d completed=%d failed=%d\n",
			q, stats.Pending, stats.Active, stats.Completed, stats.Failed)
	}

	// TaskReader: list completed tasks in the request queue
	fmt.Println("\n=== Inspector: Completed Tasks ===")
	taskResult, err := inspector.ListTasks(ctx, replydemo.CalcRequestQueue, taskqueue.TaskStateCompleted, nil)
	if err != nil {
		runtimeLog.Error("failed to list tasks", logger.FieldError, err)
	} else {
		fmt.Printf("  Total completed: %d\n", taskResult.Total)
		for _, t := range taskResult.Tasks {
			fmt.Printf("  id=%s type=%s state=%s\n", t.ID[:8], t.Type, t.State)
		}
	}

	cancel()
	replyConsumer.Stop()
	runtimeLog.Info("producer done")
}
