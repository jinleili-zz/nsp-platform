// Package main demonstrates writing logs to a file with rotation.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jinleili-zz/nsp-platform/logger"
)

func main() {
	logDir := os.Getenv("LOG_DIR")
	if logDir == "" {
		logDir = "/tmp/nsp-logger-example"
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		panic("failed to create log directory: " + err.Error())
	}
	logFile := filepath.Join(logDir, "app.log")

	cfg := logger.MultiOutputConfig("logger-file-example", logFile)
	if err := logger.Init(cfg); err != nil {
		panic("failed to initialize logger: " + err.Error())
	}
	defer logger.Sync()

	fmt.Printf("logs will be written to: %s\n\n", logFile)

	ctx := logger.ContextWithTraceID(context.Background(), "trace-file-001")
	ctx = logger.ContextWithSpanID(ctx, "span-file-001")

	orderID := "ORD-20260528-001"
	userID := "U-2001"
	amount := 299.90

	logger.Info("create order request received",
		"order_id", orderID,
		"user_id", userID,
		"amount", amount,
	)

	logger.InfoContext(ctx, "order validation passed",
		"order_id", orderID,
		"module", "checkout",
	)

	logger.Infof("order %s created for user %s, amount=%.2f", orderID, userID, amount)

	logger.Info("payment request sent",
		"module", "payment",
		"order_id", orderID,
		"channel", "wechat-pay",
	)

	logger.InfoContextf(ctx, "order %s finished with status %s", orderID, "success")

	logger.Sync()

	data, err := os.ReadFile(logFile)
	if err != nil {
		fmt.Printf("failed to read log file: %v\n", err)
		return
	}
	fmt.Println("--- log file content ---")
	fmt.Println(string(data))
}
