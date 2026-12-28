# SAGA 分布式事务模块

## 概述

SAGA 模块是一个嵌入式的分布式事务 SDK，以后台 goroutine 方式运行在业务进程中，无需独立部署。它实现了 SAGA 模式，通过补偿机制实现事务的最终一致性。

排查各服务实例使用的 SAGA 版本时，参见[平台版本与 Git 提交号](../docs/modules/version.md)。

## 核心特性

- **同步/异步步骤支持**: 支持立即返回的同步步骤和需要轮询的异步步骤
- **补偿回滚**: 步骤失败时自动逆序执行已完成步骤的补偿操作
- **崩溃恢复**: 引擎重启后自动恢复未完成的事务
- **超时处理**: 支持事务级别超时，超时后自动触发补偿
- **分布式安全**: 使用 `FOR UPDATE SKIP LOCKED` + 租约锁 + CAS 状态更新，保证多实例环境下的任务分配和状态变更安全
- **模板变量**: 支持在 URL 和 Payload 中使用模板变量引用上下文数据

## 可运行示例

仓库内提供了一个可直接运行的示例：

- `examples/saga-demo/main.go`：演示 `Submit` 直接返回后由调用方用 `Query` 轮询，以及 `SubmitAndWait` 阻塞等待终态

运行方式：

```bash
SAGA_EXAMPLE_DSN="$SAGA_EXAMPLE_DSN" go run ./examples/saga-demo
```

说明：

- 示例会优先读取 `SAGA_EXAMPLE_DSN`，未设置时回退读取 `TEST_DSN`
- 示例启动时会自动尝试执行 `saga/migrations/saga.sql`
- 示例内部自带本地 HTTP demo 服务，不需要额外准备业务服务 URL

---

## 架构设计

### 整体架构

```
┌─────────────────────────────────────────────────────────────────┐
│                        业务服务进程                               │
│  ┌───────────────────────────────────────────────────────────┐  │
│  │                      SAGA Engine                           │  │
│  │  ┌─────────────┐  ┌─────────────┐  ┌─────────────────┐   │  │
│  │  │ Coordinator │  │   Poller    │  │    Executor     │   │  │
│  │  │ (状态机驱动) │  │ (异步轮询)  │  │  (HTTP 调用)    │   │  │
│  │  └──────┬──────┘  └──────┬──────┘  └────────┬────────┘   │  │
│  │         │                │                   │            │  │
│  │         └────────────────┼───────────────────┘            │  │
│  │                          │                                │  │
│  │                   ┌──────▼──────┐                         │  │
│  │                   │    Store    │                         │  │
│  │                   │ (PostgreSQL)│                         │  │
│  │                   └─────────────┘                         │  │
│  └───────────────────────────────────────────────────────────┘  │
└─────────────────────────────────────────────────────────────────┘
```

### 核心组件

| 组件 | 文件 | 职责 |
|------|------|------|
| **Engine** | `engine.go` | 引擎入口，提供 Submit/SubmitOnce/SubmitAndWait/Query/Start/Stop API |
| **Coordinator** | `coordinator.go` | 协调器，状态机驱动事务执行流程 |
| **Executor** | `executor.go` | 执行器，负责 HTTP 调用（正向/补偿/轮询） |
| **Poller** | `poller.go` | 轮询器，处理异步步骤的状态查询 |
| **Store** | `store.go` | 持久化层，PostgreSQL 数据库操作 |
| **Template** | `template.go` | 模板引擎，渲染动态 URL 和 Payload |
| **JSONPath** | `jsonpath.go` | JSONPath 解析，用于轮询结果判断 |

---

## 状态机设计

### 事务状态流转

```
                    ┌─────────┐
                    │ pending │
                    └────┬────┘
                         │ Start
                         ▼
                    ┌─────────┐
          ┌────────│ running │────────┐
          │        └────┬────┘        │
          │             │             │
          │ Step Failed │ All Steps   │ Timeout
          │             │ Succeeded   │
          ▼             ▼             ▼
    ┌─────────────┐ ┌───────────┐ ┌─────────────┐
    │compensating │ │ succeeded │ │compensating │
    └──────┬──────┘ └───────────┘ └──────┬──────┘
           │                              │
           │ Compensation Done            │
           ▼                              ▼
      ┌────────┐                    ┌────────┐
      │ failed │                    │ failed │
      └────────┘                    └────────┘
```

### 步骤状态流转

```
同步步骤 (Sync):
  pending → running → succeeded
                   ↘ failed → compensating → compensated

异步步骤 (Async):
  pending → running → polling → succeeded
                            ↘ failed → compensating → compensated
```

---

## 数据库设计

### 表结构

在仓库根目录执行迁移脚本，创建表或为已有表补齐幂等提交字段和唯一索引。

```bash
psql "$TEST_DSN" -v ON_ERROR_STOP=1 -f saga/migrations/saga.sql
```

#### 1. saga_transactions (全局事务表)

| 字段 | 类型 | 说明 |
|------|------|------|
| id | VARCHAR(64) | 事务 ID (UUID) |
| status | VARCHAR(20) | 状态: pending/running/compensating/succeeded/failed |
| payload | JSONB | 全局负载数据 |
| current_step | INT | 当前步骤索引 |
| timeout_at | TIMESTAMPTZ | 超时时间 |
| external_key | VARCHAR(256) | 幂等提交键，唯一索引 `uq_saga_tx_external_key` 约束所有非 NULL 值 |
| definition_hash | CHAR(64) | 事务定义的 SHA-256 摘要 |
| locked_by | VARCHAR(128) | 持有锁的实例标识和领取 UUID (多实例并发控制) |
| locked_until | TIMESTAMPTZ | 锁过期时间，超过此时间其他实例可抢占 |

#### 2. saga_steps (步骤表)

| 字段 | 类型 | 说明 |
|------|------|------|
| id | VARCHAR(64) | 步骤 ID (UUID) |
| transaction_id | VARCHAR(64) | 所属事务 ID |
| step_index | INT | 步骤顺序 |
| step_type | VARCHAR(20) | 类型: sync/async |
| status | VARCHAR(20) | 步骤状态 |
| action_url | TEXT | 正向操作 URL |
| action_response | JSONB | 正向操作响应 |
| compensate_url | TEXT | 补偿操作 URL |
| poll_url | TEXT | 轮询 URL (async) |
| poll_success_path | TEXT | 成功判断 JSONPath |
| poll_success_value | TEXT | 成功期望值 |

#### 3. saga_poll_tasks (轮询任务表)

| 字段 | 类型 | 说明 |
|------|------|------|
| id | BIGSERIAL | 自增主键 |
| step_id | VARCHAR(64) | 关联步骤 ID |
| next_poll_at | TIMESTAMPTZ | 下次轮询时间 |
| locked_until | TIMESTAMPTZ | 分布式锁截止时间 |
| locked_by | VARCHAR(64) | 锁定者实例 ID |

---

## 使用指南

### SAGA 观测工具（第一期）

仓库提供一个只读的终端观测命令 `sagactl`，用于直接读取 PostgreSQL 中的
`saga_transactions`、`saga_steps`、`saga_poll_tasks` 表，快速查看事务和步骤执行状态。

基础用法：

```bash
sagactl [--dsn <dsn>] <list|failed|show|watch> [flags]
```

第一期范围：
- `list [--status <status>] [--limit N]`：按状态筛选事务，默认返回最近 100 条
- `failed [--limit N]`：查看最近失败事务，按 `finished_at` 倒序回退 `updated_at`
- `show <tx-id>`：查看单个事务详情和按顺序排列的步骤信息
- `watch <tx-id> [--interval 3s]`：终端自动刷新观察模式，适合跟踪轮询和补偿过程

状态过滤：
- `list --status` 支持 `pending`、`running`、`compensating`、`succeeded`、`failed`

帮助行为：
- `sagactl list -h`、`sagactl show -h` 等帮助命令不依赖数据库连接
- 未知子命令和参数错误会先返回本地帮助或错误，再决定是否连接数据库

第一期限制：
- 只读查询，不会修改事务状态
- 不提供重试、补偿、终止等运维动作
- 展示的是当前快照，不是完整事件时间线
- `show` / `watch` 读取事务摘要和步骤详情时使用同一个只读数据库快照，避免混合不同时间点的数据

示例：

```bash
SAGA_OBSERVER_DSN="$SAGA_OBSERVER_DSN" \
go run ./cmd/sagactl list --status running

SAGA_OBSERVER_DSN="$SAGA_OBSERVER_DSN" \
go run ./cmd/sagactl show <tx-id>

SAGA_OBSERVER_DSN="$SAGA_OBSERVER_DSN" \
go run ./cmd/sagactl watch <tx-id>

go run ./cmd/sagactl watch -h
```

### 1. 初始化引擎

```go
import "github.com/jinleili-zz/nsp-platform/saga"

// 创建引擎
engine, err := saga.NewEngine(&saga.Config{
    DSN:              os.Getenv("SAGA_EXAMPLE_DSN"),
    WorkerCount:      4,                    // 并发 Worker 数量
    PollBatchSize:    20,                   // 每次轮询批量大小
    PollScanInterval: 3 * time.Second,      // 轮询扫描间隔
    HTTPTimeout:      30 * time.Second,     // HTTP 请求超时
})
if err != nil {
    log.Fatal(err)
}

// 启动后台任务
ctx := context.Background()
if err := engine.Start(ctx); err != nil {
    log.Fatal(err)
}

// 程序退出时停止引擎
defer engine.Stop()
```

### 使用自定义 HTTP Client

```go
customClient := &http.Client{
    Timeout: 10 * time.Second,
}

engine, err := saga.NewEngine(&saga.Config{
    DSN:        os.Getenv("SAGA_EXAMPLE_DSN"),
    HTTPClient: customClient,
})
```

当 `HTTPClient` 非 nil 时，SAGA 的同步步骤、异步步骤、补偿和轮询请求都会复用该 client，`HTTPTimeout` 不再生效。

当 `Config.Logger` 为空时，SAGA 的运行时日志默认使用 `logger.Platform()`；如果应用启用了多分类日志，协调器、轮询器和执行器日志会进入 platform 分类，否则会按 `logger.Platform()` 的回退语义落到全局 logger。

### 2. 定义同步事务

```go
def, err := saga.NewSaga("order-checkout").
    AddStep(saga.Step{
        Name:             "扣减库存",
        Type:             saga.StepTypeSync,
        ActionMethod:     "POST",
        ActionURL:        "http://stock-service/api/v1/stock/deduct",
        ActionPayload:    map[string]any{"item_id": "SKU-001", "count": 2},
        CompensateMethod: "POST",
        CompensateURL:    "http://stock-service/api/v1/stock/rollback",
        CompensatePayload: map[string]any{"item_id": "SKU-001", "count": 2},
    }).
    AddStep(saga.Step{
        Name:             "创建订单",
        Type:             saga.StepTypeSync,
        ActionMethod:     "POST",
        ActionURL:        "http://order-service/api/v1/orders",
        ActionPayload:    map[string]any{"user_id": "U-001"},
        CompensateMethod: "DELETE",
        // 使用模板变量引用上一步的响应
        CompensateURL:    "http://order-service/api/v1/orders/{action_response.order_id}",
    }).
    Build()

if err != nil {
    log.Fatal(err)
}

// 提交事务
txID, err := engine.Submit(ctx, def)
if err != nil {
    log.Fatal(err)
}
logger.InfoContext(ctx, "transaction submitted", "tx_id", txID)
```

### 3. 定义异步事务（带轮询）

```go
def, err := saga.NewSaga("device-config").
    AddStep(saga.Step{
        Name:             "设备配置下发",
        Type:             saga.StepTypeAsync,  // 异步步骤
        ActionMethod:     "POST",
        ActionURL:        "http://device-service/api/v1/config/apply",
        ActionPayload:    map[string]any{"device_id": "DEV-001"},
        CompensateMethod: "POST",
        CompensateURL:    "http://device-service/api/v1/config/rollback",
        
        // 轮询配置
        PollURL:          "http://device-service/api/v1/config/status?task_id={action_response.task_id}",
        PollMethod:       "GET",
        PollIntervalSec:  10,        // 每 10 秒轮询一次
        PollMaxTimes:     30,        // 最多轮询 30 次
        PollSuccessPath:  "$.status",
        PollSuccessValue: "success",
        PollFailurePath:  "$.status",
        PollFailureValue: "failed",
    }).
    Build()
```

### 4. 使用全局 Payload

```go
def, err := saga.NewSaga("transfer").
    WithPayload(map[string]any{
        "from_account": "ACC-001",
        "to_account":   "ACC-002",
        "amount":       1000,
    }).
    WithTimeout(300). // 5 分钟超时
    AddStep(saga.Step{
        Name:          "扣款",
        Type:          saga.StepTypeSync,
        ActionMethod:  "POST",
        ActionURL:     "http://account-service/api/v1/debit",
        ActionPayload: map[string]any{
            // 引用全局 Payload
            "account": "{transaction.payload.from_account}",
            "amount":  "{transaction.payload.amount}",
        },
        CompensateMethod: "POST",
        CompensateURL:    "http://account-service/api/v1/credit",
        CompensatePayload: map[string]any{
            "account": "{transaction.payload.from_account}",
            "amount":  "{transaction.payload.amount}",
        },
    }).
    AddStep(saga.Step{
        Name:          "入账",
        Type:          saga.StepTypeSync,
        ActionMethod:  "POST",
        ActionURL:     "http://account-service/api/v1/credit",
        ActionPayload: map[string]any{
            "account": "{transaction.payload.to_account}",
            "amount":  "{transaction.payload.amount}",
        },
        CompensateMethod: "POST",
        CompensateURL:    "http://account-service/api/v1/debit",
        CompensatePayload: map[string]any{
            "account": "{transaction.payload.to_account}",
            "amount":  "{transaction.payload.amount}",
        },
    }).
    Build()
```

### 5. 阻塞等待终态

```go
txID, status, err := engine.SubmitAndWait(ctx, def)
if errors.Is(err, saga.ErrTransactionFailed) {
    log.Printf("事务最终失败 txID=%s status=%s last_error=%s", txID, status.Status, status.LastError)
    return
}
if errors.Is(err, saga.ErrTransactionDisappeared) {
    log.Printf("事务在等待期间消失 txID=%s err=%v", txID, err)
    return
}
if err != nil {
    log.Fatal(err)
}

log.Printf("事务成功 txID=%s status=%s", txID, status.Status)
```

说明：

- `Submit` 适合异步提交后由调用方自行轮询或观测。
- `engine.SubmitOnce(ctx, externalKey, def)` 要求外部键非空。首次提交后若未收到响应，可用相同的键和定义重试。重放返回原事务 ID，不重复入队。成功时将最终 ID 写入 `def.ID`，失败时保留原值。
- 定义摘要覆盖名称、超时、初始 payload 和有序步骤，不包含 `def.ID`。同一键对应不同定义时，可用 `errors.Is(err, saga.ErrSagaDefinitionConflict)` 判断冲突。
- 配置了 `CredentialStore` 且有步骤指定 `AuthAK` 时，`SubmitOnce` 会先查询外部键。已有事务的重放和冲突判断均无需访问凭证存储。新提交仍校验凭证，并发插入遇到唯一键冲突时重新查询。执行步骤时的签名仍需有效凭证。
- `SubmitAndWait` 适合当前请求必须拿到最终结果的场景。
- `Query` 在事务不存在时返回 `ErrTransactionNotFound`；调用方应使用 `errors.Is(err, saga.ErrTransactionNotFound)` 判断。
- `SubmitAndWait` 只控制当前调用的等待生命周期；事务自身超时仍由 `WithTimeout` 控制。
- 当事务进入 `running` 后，同步步骤出站请求和异步步骤等待都会感知事务级超时；到达事务 deadline 时会优先在当前执行路径内切换到补偿流程。
- `ErrTransactionFailed`、`ErrTransactionNotFound` 与 `ErrTransactionDisappeared` 可能被包装，调用方应使用 `errors.Is` 判断。
- 事务终态 `LastError` 语义：补偿全部成功时保留触发补偿的根因（步骤失败时为 `step[<i>] <name> failed: <原因>`；超时触发时为超时原因）；存在补偿失败时为 `compensation partially failed: step[<i>] <name>: <第一个补偿失败错误>`（保留固定前缀供监控 grep）。步骤级 `LastError` 语义不变。
- 当 `SubmitAndWait` 因上下文取消、查询基础设施错误或 `ErrTransactionDisappeared` 返回错误时，`status` 只保证是最后一次已知状态，可能为 `nil`；读取 `status.Status` 前应先判空。
- `SubmitAndWait` 可被多个 goroutine 并发安全调用。
- `SubmitAndWait` 依赖至少一个连接同一存储的运行中 engine 实例推进事务，不要求必须由当前实例执行。
- 当 `WorkerCount <= 0` 时，`NewEngine` 和 `NewCoordinator` 都将并发数设为 4。
- 事务扫描失败日志包含 `instance_id`。续租和释放失败日志还包含 `tx_id`，有追踪信息时会带上 `trace_id` 和 `span_id`。步骤恢复和轮询失败日志包含 `tx_id` 和 `step_id`。
- 引擎启动时和每个 `CoordScanInterval`（默认 5 秒）发现未持锁或租约过期的非终态事务。每轮最多发现 100 条，受本地队列剩余容量限制。入队失败仍返回已持久化的 ID，后续扫描会再次调度。超时扫描只负责调度，已经进入补偿的事务保留原始失败原因。
- PostgreSQL 在 worker 开始处理时才领取事务。默认租约为 5 分钟，每隔租期的三分之一续租。事务表的 `locked_by` 为实例标识前 90 个字符加斜线和本次领取的 UUID。续租和受租约保护的写入在取得事务行锁后按数据库时钟校验归属和有效期。失去租约后停止推进。停机时独立尝试释放租约，最多等待 5 秒。
- 从 `running` 切换到 `compensating` 时，只有确认更新成功才继续执行补偿。写入报错或状态不匹配时，协调器结束本轮处理并尝试释放租约。后续扫描会重新调度仍需处理的事务。
- 正向请求成功后，同步步骤将响应和成功状态一起提交，异步步骤将响应、`polling` 和轮询任务一起提交。写入失败先重试本地保存，仍失败则尽量保留响应。恢复时已记录响应的 `running` 步骤只补写本地状态，超时后可补偿。没有结果记录且事务尚未超时时，使用原步骤 ID 作为 `X-Idempotency-Key` 重发。下游须对该键去重并返回原结果。远端成功后若数据库持续不可写且已超过事务期限，需人工核对未确认的副作用。
- 恢复时按连续成功的步骤补写落后的 `CurrentStep`。异步通知只唤醒当前步骤复查。等待期间默认每秒读取一次步骤，单次读取最多 2 秒且受事务期限约束。读失败后按 2、4、8、16、30 秒退避。步骤等待上限默认 10 分钟，届时先复查持久化状态。事务超时可中断复查、退避和最终成功写入。成功写入受事务期限和 5 秒写入上限约束。事务到期且提交结果不明时，只有仍处于 `running` 的事务能切换到补偿。停机取消等待不会触发补偿。
- 若响应中的零字符或超大数字超出 PostgreSQL JSONB 的表示范围，SDK 将该对象的 JSON 文本作为 JSONB 字符串保存。普通响应仍存为对象。Store 与 observer 均还原原对象。直接查询该列可用 `action_response #>> '{}'` 取得 JSON 文本。旧版本无法读取这类特殊记录，多实例部署请统一升级。
- 正向异步请求已受理、轮询次数耗尽仍无法确认结果时，事务回滚会补偿该步骤。下游明确返回失败时，仍只回滚先前的成功步骤。补偿接口应支持按原动作标识取消尚未完成的任务并幂等处理。
- PostgreSQL 轮询器按任务 ID、持有者和本次领取的到期时间校验租约。轮询成功、明确失败或次数耗尽时，一次提交步骤结果、完成时间、计数和轮询任务的物理删除，提交成功后才通知。`PollMaxTimes` 包含本次尝试和请求错误，最后一次仍可成功。持久化失败时可能重复查询下游，轮询接口应允许重复调用。
- 轮询任务的 `locked_by` 保留不超过 64 个字符的实例名，超长时使用完整实例名的 SHA-256 十六进制摘要。单次轮询租约为 2 分钟，不续期。建议将轮询 HTTP 超时设为小于 2 分钟并为提交预留时间，默认 HTTP 超时 30 秒。使用自定义 HTTPClient 时请在客户端设置超时。事务进入补偿后，迟到的轮询结果不会覆盖此前保存的响应，也不会增加计数。终态事务的残留任务会在再次被领取时清理。
- 若补偿过程中停机或补偿状态写入失败，恢复后使用原 `<stepID>-compensate` 键重试未确认的补偿。下游补偿也需要按键去重。
- 以上原子提交和租约校验由内置 PostgreSQL 实现提供。公开 `Store` 接口签名不变，独立自定义存储仍需自行保证并发写入安全。
- 动态 JSON 数据中的数字按 `json.Number` 解码，避免 URL、补偿和查询中的大整数失真。直接对数字做 `float64` 类型断言的代码需调整。

### 6. 查询事务状态

```go
status, err := engine.Query(ctx, txID)
if errors.Is(err, saga.ErrTransactionNotFound) {
    log.Printf("事务不存在 txID=%s", txID)
    return
}
if err != nil {
    log.Fatal(err)
}

logger.InfoContext(ctx, "事务状态",
    "tx_id", status.ID,
    "status", status.Status,
    "current_step", status.CurrentStep,
)

for _, step := range status.Steps {
    logger.InfoContext(ctx, "步骤状态",
        "tx_id", status.ID,
        "step_index", step.Index,
        "step_name", step.Name,
        "step_status", step.Status,
    )
}
```

---

## 模板变量语法

在 URL 和 Payload 中可以使用以下模板变量：

| 语法 | 说明 | 示例 |
|------|------|------|
| `{action_response.field}` | 当前步骤的响应字段 | `{action_response.order_id}` |
| `{step[N].action_response.field}` | 指定步骤的响应字段 | `{step[0].action_response.user_id}` |
| `{transaction.payload.field}` | 全局 Payload 字段 | `{transaction.payload.amount}` |

### 示例

```go
// 在 URL 中使用
CompensateURL: "http://order-service/api/v1/orders/{action_response.order_id}"

// 在 Payload 中使用
ActionPayload: map[string]any{
    "order_id": "{step[0].action_response.order_id}",
    "amount":   "{transaction.payload.amount}",
}
```

---

## JSONPath 语法

用于轮询结果判断，支持以下语法：

| 语法 | 说明 | 示例 |
|------|------|------|
| `$.field` | 顶层字段 | `$.status` |
| `$.nested.field` | 嵌套字段 | `$.result.code` |
| `$.array[N].field` | 数组索引 | `$.items[0].status` |

### 示例

```go
// 轮询响应: {"result": {"status": "success", "message": "ok"}}

PollSuccessPath:  "$.result.status"
PollSuccessValue: "success"
```

### HTTP 响应判定

`saga` 对 `Action`、`Compensate`、`Poll` 三类 HTTP 子事务统一要求响应满足以下条件才视为成功：

- HTTP 状态码在 `200-299`
- 响应体非空
- 响应体是 JSON object
- 顶层 `code` 字段字符串化后等于 `"0"`

任一条件不满足都会被视为失败。

异步步骤的 `Poll` 还会继续使用 `PollSuccessPath` / `PollFailurePath` 判断业务终态。
例如 `{"code":"0","status":"processing"}` 只表示轮询请求成功，步骤仍会保持 `polling`。

---

## 配置参数

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `DSN` | string | - | PostgreSQL 连接串 (必填) |
| `WorkerCount` | int | 4 | 并发 Worker 数量 |
| `PollBatchSize` | int | 20 | 每次轮询扫描的任务数 |
| `PollScanInterval` | Duration | 3s | 轮询扫描间隔 |
| `CoordScanInterval` | Duration | 5s | 协调器扫描间隔 |
| `HTTPTimeout` | Duration | 30s | 单次 HTTP 请求超时时间；若事务 deadline 更早，前向步骤会先受事务级超时约束 |
| `HTTPClient` | `*http.Client` | nil | 可选，自定义出站 HTTP client；非 nil 时忽略 `HTTPTimeout`，但事务级超时仍会通过 request context 生效 |
| `InstanceID` | string | auto | 实例 ID (自动生成: hostname-pid) |
| `Logger` | `logger.Logger` | `logger.Platform()` | 可选，SAGA 运行时 logger；后台路径会优先从事务 payload 恢复 trace 上下文 |
| `LeaseDuration` | Duration | 5m | 分布式锁租约时长 (Coordinator 内部配置) |

---

## 运行测试

```bash
# 从仓库根目录运行。测试账号需要建 schema 的权限，未配置时跳过数据库用例。
TEST_DSN="$TEST_DSN" go test -race -count=1 ./saga/...
```

---

## 最佳实践

### 1. 幂等性设计

所有被调用的服务接口应该是幂等的，因为：
- 网络超时可能导致重试
- 崩溃恢复可能重新执行步骤

正向请求的 `X-Idempotency-Key` 为步骤 ID，补偿请求使用 `<stepID>-compensate`。服务端应按键去重。轮询请求不发送该头，查询应允许重复执行。

### 2. 补偿接口设计

- 补偿接口也应该是幂等的
- 补偿操作应该能处理"未执行"的情况（如订单不存在时删除订单应返回成功）

### 3. 超时设置

```go
saga.NewSaga("name").
    WithTimeout(300). // 设置合理的超时时间
    AddStep(...)
```

### 4. 监控告警

关注以下指标：
- `saga_transactions` 表中 `status = 'failed'` 的记录
- `status = 'compensating'` 且长时间未变化的记录
- `saga_poll_tasks` 表中 `locked_until` 过期的任务
- `saga_transactions` 表中 `locked_until` 过期但状态仍为 running 的事务（可能需要人工介入）

---

## 错误处理

| 场景 | 处理方式 |
|------|----------|
| 步骤执行失败 | 自动触发补偿流程 |
| 轮询超时 | 标记步骤失败，触发补偿 |
| 补偿失败 | 记录错误，事务标记为 failed，需人工介入 |
| 引擎崩溃 | 重启后自动恢复未完成事务 |

---

## 多实例并发安全

SAGA 模块支持多实例部署，通过以下机制保证并发安全：

### 1. 分布式锁机制

每个事务在被处理前需要获取分布式锁：

```
saga_transactions 表新增字段：
- locked_by:    VARCHAR(128)  -- 持有锁的实例标识和领取 UUID
- locked_until: TIMESTAMPTZ   -- 锁过期时间
```

锁获取规则（`ClaimTransaction`）：
- 仅当 `locked_by IS NULL` 或 `locked_until < NOW()` 或 `locked_by = 本实例` 时可获取
- 支持可重入（同一实例可续期）
- 仅对非终态事务（pending/running/compensating）加锁

### 2. CAS 状态更新

状态变更使用 Compare-And-Swap 语义（`UpdateTransactionStatusCAS`）：

```sql
UPDATE saga_transactions
SET status = $new_status
WHERE id = $id AND status = $expected_status
```

仅当当前状态匹配预期时才更新，防止并发覆盖。

### 3. 任务扫描安全

内置引擎只扫描可领取的事务 ID，进入本地队列时不持有租约。worker 原子领取后才驱动状态机。轮询任务仍通过 `FOR UPDATE SKIP LOCKED` 领取，过期的 Poller 不能释放、改期或删除后来者的任务。

### 4. 崩溃恢复

实例崩溃后：
1. 其持有的锁会在 `locked_until` 过期后自动释放
2. 其他实例在下次扫描时可接管未完成事务
3. 默认租约时长 5 分钟，可通过 `LeaseDuration` 配置
4. 活跃事务的超时优先由当前执行路径感知并触发补偿；超时扫描主要用于接管未被活跃执行者处理的超时事务

### 5. 实例标识

每个实例需要唯一的 `InstanceID`：
- 默认自动生成：`hostname-pid`
- 可通过配置显式指定
- 用于锁归属识别和锁释放验证

---

## 文件结构

```
nsp-platform/
└── saga/
    ├── migrations/saga.sql        # 建表与增量升级
    ├── store_runtime.go           # 状态提交和租约检查
    ├── coordinator.go             # 协调器（状态机驱动）
    ├── definition.go              # SAGA/Step 定义结构
    ├── engine.go                  # 引擎入口 API
    ├── executor.go                # HTTP 执行器
    ├── jsonpath.go                # JSONPath 解析
    ├── poller.go                  # 异步轮询器
    ├── saga_test.go               # 单元测试
    ├── saga_integration_test.go   # 多实例集成测试
    ├── store.go                   # PostgreSQL 持久化
    ├── template.go                # 模板变量渲染
    └── README.md                  # 本文档
```
