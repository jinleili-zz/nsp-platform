# TraceID 支持灵活长度（16 或 32 位）

## 背景

当前 trace 包的 TraceID 硬编码为 32 位 hex 字符串（128bit）。上游系统传入 16 位 hex（64bit）的 TraceID 时，会被 `isValidHexString(traceID, 32)` 校验拒绝并重新生成，导致跨系统链路断裂。

## 目标

支持接受 16 位和 32 位两种长度的 TraceID，保留原始长度不进行补零转换。内部自生成的 TraceID 仍为 32 位。

## 设计

### 核心变更

在 `trace/propagator.go` 新增 `isValidTraceID()` 函数：

```go
func isValidTraceID(s string) bool {
    return isValidHexString(s, 16) || isValidHexString(s, 32)
}
```

替换所有 `isValidHexString(traceID, 32)` 为 `isValidTraceID(traceID)`。

### 改动范围

| 文件 | 改动 |
|------|------|
| `trace/propagator.go` | 新增 `isValidTraceID()`，替换 Extract/TraceFromMetadata 中的校验，更新注释 |
| `trace/context.go` | 更新 TraceID 字段注释 |
| `trace/trace_test.go` | 新增 16 位 traceID 测试用例，修改长度断言 |
| `DOCUMENTATION.md` | 更新 trace ID 长度描述 |
| `DEVELOPER_GUIDE.md` | 更新 trace ID 长度描述 |
| `docs/modules/trace.md` | 更新 trace ID 长度描述 |
| `docs/trace.md` | 更新 trace ID 长度描述 |
| `docs/prompts/PROMPT_trace.md` | 更新 trace ID 长度描述 |
| `docs/prompts/AGENTS.md` | 更新 trace ID 长度描述 |

### 不变的部分

- `NewTraceID()` 继续生成 32 位
- SpanId 继续只接受 16 位
- `isValidHexString()` 保留，用于 SpanId 校验
- `logger/context.go` 无需修改（只存取字符串，无长度校验）
- `taskqueue/asynqbroker/trace_envelope.go` 无需修改（通过 TraceFromMetadata 间接受效）

## 兼容性

纯向下兼容改动（放宽校验）。API 签名不变，旧 32 位 ID 依然有效，滚动部署安全。
