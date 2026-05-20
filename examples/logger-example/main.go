// Package main demonstrates the NSP logger module.
package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jinleili-zz/nsp-platform/logger"
)

func main() {
	cfg := logger.DevelopmentConfig("logger-example")
	if err := logger.Init(cfg); err != nil {
		panic("failed to initialize logger: " + err.Error())
	}
	defer logger.Sync()

	ctx := logger.ContextWithTraceID(context.Background(), "trace-example-001")
	ctx = logger.ContextWithSpanID(ctx, "span-example-001")

	orderID := "ORD-20260401-001"
	userID := "U-1001"
	amount := 199.90

	// key-value 风格：message 固定，业务数据通过字段输出。
	logger.Info("create order request received",
		"order_id", orderID,
		"user_id", userID,
		"amount", amount,
	)

	// 带 context 的 key-value 风格：自动附加 trace_id / span_id。
	logger.InfoContext(ctx, "order validation passed",
		"order_id", orderID,
		"module", "checkout",
	)

	// printf 风格：动态内容直接格式化到 message 中。
	logger.Infof("order %s created for user %s, amount=%.2f", orderID, userID, amount)

	// 结构化字段：适合把业务上下文作为 key-value 输出。
	logger.Info("payment request sent",
		"module", "payment",
		"order_id", orderID,
		"channel", "wechat-pay",
	)

	// 带 context 的 printf 风格：格式化 message，同时保留 trace 字段。
	logger.InfoContextf(ctx, "order %s finished with status %s", orderID, "success")

	// ---------------------------------------------------------------
	// 场景：打印反序列化后的结构体
	// ---------------------------------------------------------------

	type SwitchConfig struct {
		SwitchID string   `json:"switch_id"`
		VLANID   int      `json:"vlan_id"`
		Ports    []string `json:"ports"`
	}

	// 模拟从外部接口拿到的 JSON 响应
	rawJSON := `{"switch_id":"SW-001","vlan_id":100,"ports":["ge-0/0/1","ge-0/0/2"]}`

	var switchCfg SwitchConfig
	if err := json.Unmarshal([]byte(rawJSON), &switchCfg); err != nil {
		logger.Error("failed to unmarshal switch config", logger.FieldError, err)
		return
	}

	// ---------------------------------------------------------------
	// 更直观的做法：逐字段输出 vs Sugar 调试格式化
	// ---------------------------------------------------------------

	// 做法 1（推荐，生产适用）：逐字段输出，每个字段独立可检索、可读性好
	//   输出: {"switch_id":"SW-001", "vlan_id":100, "ports":["ge-0/0/1","ge-0/0/2"]}
	logger.Info("switch config loaded",
		"switch_id", switchCfg.SwitchID,
		"vlan_id", switchCfg.VLANID,
		"ports", switchCfg.Ports,
	)

	// 做法 2（调试场景）：Infof 内部就是 Sugar，直接用 %+v 格式化结构体，输出 Go 原生字段名
	//   输出: switch config: {SwitchID:SW-001 VLANID:100 Ports:[ge-0/0/1 ge-0/0/2]}
	logger.Infof("switch config: %+v", switchCfg)

	// 做法 3（调试场景）：Infof 用 %#v 输出 Go 语法字面量（含类型名）
	//   输出: main.SwitchConfig{SwitchID:"SW-001", VLANID:100, Ports:[]string{"ge-0/0/1", "ge-0/0/2"}}
	logger.Infof("switch config (verbose): %#v", switchCfg)

	// ---------------------------------------------------------------
	// 场景：手里已经有了一段 JSON 字符串，如何直观输出？
	// ---------------------------------------------------------------

	// 模拟：从 HTTP 响应 / 文件读到的 JSON 字符串
	jsonStr := `{"switch_id":"SW-001","vlan_id":100,"ports":["ge-0/0/1","ge-0/0/2"]}`

	// 做法 A：直接作为 string 字段传入 → 双重转义，可读性差（不推荐）
	//   输出: "config_json": "{\"switch_id\":\"SW-001\",...}" ← 引号被转义
	logger.Info("config from response (string field)", "config_json", jsonStr)

	// 做法 B：转为 json.RawMessage 再传入 → 原样嵌入外层 JSON，不双重转义
	//   输出: "config_json": {"switch_id":"SW-001","vlan_id":100,...} ← 直接是 JSON 对象
	var rawMsg json.RawMessage = []byte(jsonStr)
	logger.Info("config from response (RawMessage)", "config_json", rawMsg)

	// 做法 C（推荐）：反序列化后再逐字段输出 → 最清晰、可检索
	var cfgFromJSON SwitchConfig
	_ = json.Unmarshal([]byte(jsonStr), &cfgFromJSON)
	logger.Info("config from response (deserialized)",
		"switch_id", cfgFromJSON.SwitchID,
		"vlan_id", cfgFromJSON.VLANID,
		"ports", cfgFromJSON.Ports,
	)

	// ---------------------------------------------------------------
	// 场景：字符串中包含 \n 等特殊字符
	// ---------------------------------------------------------------

	// 模拟一个包含换行符的文本（例如配置文件内容、CLI 输出等）
	multiLineText := "line1: interface ge-0/0/1\nline2: vlan-id 100\nline3: description uplink"
	fmt.Printf("[raw text]\n%s\n", multiLineText)

	// key-value 风格（推荐）：换行符被转义为 \n，日志保持单行结构，不破坏采集
	logger.Info("multi-line text in field", "content", multiLineText)

	// printf 风格（不推荐）：换行符被实际输出，一条日志跨多行，会破坏日志采集器的行切分
	logger.Infof("received multi-line content:\n%s", multiLineText)
}
