// File: main.go
// Package main - 复现 demo：gin 请求超时 vs saga 后台执行的状态不一致问题
//
// 用法（三个子命令，建议分别在不同终端运行）：
//
//	go run ./examples/saga-timeout-repro b       # 启动服务B（慢接口），监听 :18081
//	go run ./examples/saga-timeout-repro a       # 启动服务A（gin + saga），监听 :18080
//	go run ./examples/saga-timeout-repro client  # 发起一次客户端请求
//
// 服务A 依赖 PostgreSQL，DSN 通过环境变量 SAGA_REPRO_DSN 传入，例如：
//
//	SAGA_REPRO_DSN="host=localhost port=5432 user=xxx password=xxx dbname=saga_repro sslmode=disable"
//
// 可调环境变量：
//
//	B_ADDR            服务B地址（默认 http://127.0.0.1:18081）
//	GIN_TIMEOUT_MS    模拟客户端/gin 层超时毫秒数（默认 5000）
//	SAGA_TIMEOUT_SEC  saga 事务超时秒数（默认 60）
//	B_LATENCY_MS      服务B create 接口耗时毫秒数（默认 6000）
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jinleili-zz/nsp-platform/saga"
)

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func ts() string { return time.Now().Format("15:04:05.000") }

// ---------------- 服务B：模拟慢业务接口 ----------------

func runB() {
	mux := http.NewServeMux()

	// 正向接口：耗时 ?latency_ms=（或 B_LATENCY_MS）后返回成功
	mux.HandleFunc("/api/vlan/create", func(w http.ResponseWriter, r *http.Request) {
		latencyMS := envInt("B_LATENCY_MS", 6000)
		if q := r.URL.Query().Get("latency_ms"); q != "" {
			if n, err := strconv.Atoi(q); err == nil {
				latencyMS = n
			}
		}
		latency := time.Duration(latencyMS) * time.Millisecond
		log.Printf("[B] %s create 收到请求, 将耗时 %v", ts(), latency)
		time.Sleep(latency)
		// 注意：即使客户端（服务A）已经断开/超时，B 依然完成了资源创建
		log.Printf("[B] %s create 处理完成, 返回成功", ts())
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":"0","data":{"name":"xl-test-nsp","status":1}}`)
	})

	// 补偿接口：只要被调用就说明 saga 执行了补偿
	mux.HandleFunc("/api/vlan/delete", func(w http.ResponseWriter, r *http.Request) {
		log.Printf("[B] %s delete(补偿) 被调用 !!! tx=%s", ts(), r.Header.Get("X-Saga-Transaction-Id"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":"0","data":{}}`)
	})

	log.Printf("[B] listening on :18081")
	log.Fatal(http.ListenAndServe(":18081", mux))
}

// ---------------- 服务A：gin + saga SubmitAndWait ----------------

func runA() {
	dsn := os.Getenv("SAGA_REPRO_DSN")
	if dsn == "" {
		log.Fatal("SAGA_REPRO_DSN is required")
	}
	bAddr := envStr("B_ADDR", "http://127.0.0.1:18081")
	ginTimeout := time.Duration(envInt("GIN_TIMEOUT_MS", 5000)) * time.Millisecond
	sagaTimeoutSec := envInt("SAGA_TIMEOUT_SEC", 60)

	engine, err := saga.NewEngine(&saga.Config{DSN: dsn})
	if err != nil {
		log.Fatalf("[A] new engine: %v", err)
	}
	// 关键：engine 以后台 context 启动，与单个请求的 gin context 无关
	if err := engine.Start(context.Background()); err != nil {
		log.Fatalf("[A] start engine: %v", err)
	}
	defer engine.Stop()

	r := gin.New()
	r.Use(gin.Recovery())

	// 模拟"客户端请求服务A的超时时间是5s"：gin 层给 request context 加 deadline
	r.Use(func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), ginTimeout)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})

	r.POST("/demo", func(c *gin.Context) {
		log.Printf("[A] %s 收到客户端请求", ts())

		builder := saga.NewSaga("create-vlan").WithTimeout(sagaTimeoutSec)
		if os.Getenv("TWO_STEPS") == "1" {
			// 场景3：第一步快（成功）+ 第二步慢（被 saga 超时打断）→ 触发对第一步的真实补偿
			builder.AddStep(saga.Step{
				Name:             "create-vlan-fast",
				Type:             saga.StepTypeSync,
				ActionMethod:     "POST",
				ActionURL:        bAddr + "/api/vlan/create?latency_ms=500",
				CompensateMethod: "POST",
				CompensateURL:    bAddr + "/api/vlan/delete",
			})
		}
		def, err := builder.
			AddStep(saga.Step{
				Name:             "create-vlan",
				Type:             saga.StepTypeSync,
				ActionMethod:     "POST",
				ActionURL:        bAddr + "/api/vlan/create",
				CompensateMethod: "POST",
				CompensateURL:    bAddr + "/api/vlan/delete",
			}).
			Build()
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}

		txID, status, err := engine.SubmitAndWait(c.Request.Context(), def)
		var stStr, leStr string
		if status != nil {
			stStr = status.Status
			leStr = status.LastError
		}
		log.Printf("[A] %s SubmitAndWait 返回: txID=%s err=%v | errors.Is(err,context.Canceled)=%v errors.Is(err,context.DeadlineExceeded)=%v errors.Is(err,saga.ErrTransactionFailed)=%v | status=%q LastError=%q",
			ts(), txID, err,
			errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, saga.ErrTransactionFailed),
			stStr, leStr)
		if err != nil {
			// 与生产一致：超时后给客户端返回错误
			c.JSON(504, gin.H{"tx_id": txID, "error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"tx_id": txID, "status": status.Status})
	})

	log.Printf("[A] listening on :18080 (gin timeout=%v, saga timeout=%ds)", ginTimeout, sagaTimeoutSec)
	log.Fatal(r.Run(":18080"))
}

// ---------------- 客户端 ----------------

func runClient() {
	// 客户端自身不设置超时（超时由 gin 中间件模拟，便于观察完整链路）
	start := time.Now()
	resp, err := http.Post("http://127.0.0.1:18080/demo", "application/json", nil)
	if err != nil {
		log.Fatalf("[client] request failed after %v: %v", time.Since(start), err)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	log.Printf("[client] HTTP %d after %v: %v", resp.StatusCode, time.Since(start).Round(time.Millisecond), body)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: go run ./examples/saga-timeout-repro [b|a|client]")
		os.Exit(1)
	}
	switch os.Args[1] {
	case "b":
		runB()
	case "a":
		runA()
	case "client":
		runClient()
	default:
		fmt.Println("unknown subcommand:", os.Args[1])
		os.Exit(1)
	}
}
