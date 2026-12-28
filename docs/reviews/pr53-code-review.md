# PR #53 自动代码评审记录

2026-12-15 · `bugfix/saga-taskqueue-reliability` · 评审版本 `a3f2364` · 对比基线 `fa6b4d4`

**没有必须修改的项。** 五个角度的独立评审共提出 9 条候选问题，逐条对照代码打分后全部低于 80 分的报告门槛，因此没有在 PR 上留评论。评审同时提出 4 条线索，2026-12-16 核实后均不需要修改。两项候选核实属实、与本 PR 的改动直接相关，建议顺手处理，不影响合并。

## 评审方法

- 评审对象是 PR #53 相对 `main`（`fa6b4d4`）的 69 个变更文件。五个评审各自独立，只看一个角度：仓库指令合规（`CLAUDE.md`、`AGENTS.md`）、只看改动的明显缺陷、git 历史与 blame、以往 PR 的评论、代码内注释的约束。前三个没有提出问题，后两个共提出 9 条候选。
- 每条候选交给另一个独立评审，对照代码核实每项事实后按 0–100 打分，80 分以上才写入 PR 评论。
- 评审以阅读代码为主，没有运行测试。测试结果见[平台 SDK 独立评审与修复报告](platform-reliability-final-review.md)。

## 候选问题与打分

| 分数 | 候选问题 | 没过线的原因 | 去向 |
| --- | --- | --- | --- |
| 50 | Saga 新增日志缺字段。[协调器](../../saga/coordinator.go)的「transaction lease renewal failed」告警没有 `trace_id`/`span_id`，发现事务的两条错误日志不再带实例标识。 | 属实，但只影响可观测性，告警仍带 `tx_id`。 | 建议顺手改 |
| 50 | [`NewCoordinator`](../../saga/coordinator.go) 回填默认值时漏掉 `WorkerCount`。 | 零值配置不启动 worker 在基线上已存在，经 `NewEngine` 的路径不受影响。 | 建议顺手改 |
| 40 | [`TaskState`](../../taskqueue/inspector.go) 的类型注释仍写「不做合并」，而本 PR 新增的注释让读者去看它。 | 纯文档。合并行为在基线上已存在，本 PR 只改了注释。 | 不用改 |
| 25 | [`Executor.ExecuteStep`](../../saga/executor.go) 的返回值说明没有覆盖新增的 `ctx.Err()` 和两类内部错误。 | 该注释在基线上就不完整，仓库内没有包外的驱动循环。 | 不用改 |
| 25 | `SubmitOnce` 和 `ErrSagaDefinitionConflict` 没有进接口清单（`AGENTS.md`、`docs/saga.md`、`docs/modules/saga.md`）。 | PR #52 遗留，相关行本 PR 未改。 | 可另开 PR |
| 25 | `LockedBy` 的字段注释仍写「实例 ID」（[observer](../../saga/observer/reader.go)）。 | 行为变化是有意的，升级注意事项已写明监控需调整。 | 不用改 |
| 10 | 轮询返回 `code != "0"` 时仍按瞬时错误重试到预算耗尽。 | 基线行为。PR #40 的设计文档明确不把 `code != "0"` 定义为不可重试。本 PR 把耗时从最多 10 分钟缩短到约 5 分钟。 | 不用改 |
| 10 | [`Load`](../../config/viper.go) 先启动监听、`OnChange` 后注册之间存在丢事件窗口。 | 窗口与基线完全相同，本 PR 没有改变。 | 不用改 |
| 0 | [`SubmitOnce`](../../saga/engine.go) 先校验凭证，再查重放分支。 | 问题属实，但由 PR #52 引入，相关行本 PR 未改。 | 可另开 PR |

## 线索核实

| 线索 | 核实结果 |
| --- | --- |
| 手动 `Renew` 遇到 `ErrExtendFailed` 会停止 Watchdog，此时 Redis 上的续期可能已经成功。 | 符合预期。[锁实现](../../lock/redis.go)把它当作确认失锁。redsync v4.16.0 只在多数节点续期成功、但往返耗时达到 99% TTL 以上时返回该错误，调用方得到 `ErrLockExpired`，知道锁已不可靠。Watchdog 自身单次续租的上限是 TTL/3，不会进入这条路径。 |
| 成功写入的超时守卫用数据库时钟，协调器用应用时钟。 | 机制属实，不阻塞。[存储层](../../saga/store.go)用 `timeout_at > clock_timestamp()` 拒绝超时后写入 `succeeded`。协调器的超时判断和 `timeout_at` 的生成都用应用时钟。应用时钟落后于数据库时，压着截止时间完成的事务写不进成功，会在应用时钟也越过截止时间后按超时补偿。只在有时钟偏差且事务恰好压线完成时出现。 |
| `triggerCompensation` 在租约失效后可能空转。 | 触发条件苛刻，不阻塞。需要事务已超时、租约在数据库中已失效，而 `keepLease` 还没取消上下文。循环每轮得到 `errLeaseLost` 后继续，`keepLease` 续租失败即取消，循环自行结束，期间不改任何状态。 |
| `action_response #>> '{}'` 读取字符串形式的响应对 PostgreSQL 版本有要求。 | 不阻塞。评审提出需要 PostgreSQL 11 及以上，这个版本边界没有查证。本次测试使用 PostgreSQL 16.2，基线上这类响应本来就无法写入。 |

## 建议顺手改的两项

1. **Saga 日志字段**。[日志规格](../../openspec/specs/saga-runtime-logging/spec.md)要求后台路径先重建事务级 trace 再输出日志，日志至少带 `tx_id`、`step_id` 或实例标识。`a3f2364` 中的缺口：
   - `saga/coordinator.go` 的 `keepLease`（第 277 行）和 `release`（第 228 行）只有 `tx_id`，上下文没有重建 trace。`keepLease` 在第 319 行启动，早于第 348 行的 `rehydrateSagaTraceContext`。基线版本的续租失败告警在重建 trace 之后的上下文上输出，并带实例标识。
   - `discover` 的两条错误日志（第 195、213 行）不带实例标识。基线版本对应的两条日志带 `sagaFieldInstance`。
   - 第 493、702 行不带任何标识。第 542、599、676 行和 `saga/poller.go` 第 307、334 行只带 `step_id`。
2. **`WorkerCount` 回填**。`saga/coordinator.go` 第 73-85 行回填了 `ScanInterval`、`TimeoutScanInterval`、`LeaseDuration` 和 `AsyncStepTimeout`，没有处理 `WorkerCount`。字段注释写的是 `default: 4`（第 21 行），`Start` 按它启动 worker（第 106 行）。不经过 `NewEngine`、直接用零值配置调用 `NewCoordinator` 时会启动 0 个 worker，事务停在 `pending` 或 `running`。基线上这类配置会在 `time.NewTicker(0)` 处 panic；本 PR 回填 `TimeoutScanInterval` 之后变成静默空转。修法是在回填块里加上与 `NewEngine`（`saga/engine.go` 第 132-134 行）相同的判断。

## 可另开 PR 的两项

均为 PR #52（`fa6b4d4`）引入，本 PR 没有改动相关行：

- **`SubmitOnce` 先校验凭证，再查重放**。`saga/engine.go` 第 269 行先调用 `e.submit`，其中第 302 行做凭证校验；只有写入撞上唯一键（第 273 行），才在第 277 行按 `external_key` 查已有事务。首次提交已落库但响应丢失后，凭证被禁用或凭证存储抖动时，重试既拿不到事务 ID，也得不到 `ErrSagaDefinitionConflict`。来源是 PR #52 合并后 Codex 的[评论](https://github.com/jinleili-zz/nsp-platform/pull/52#discussion_r4842249819)，尚无回复。
- **接口清单缺 `SubmitOnce` 和 `ErrSagaDefinitionConflict`**。`AGENTS.md` 第 218-224 行的引擎方法清单，以及 `docs/saga.md`、`docs/modules/saga.md` 第 71-77 行的接口清单。本 PR 给这三份文档各加了一句 `def.ID` 的写入时机，但没有补接口本身。幂等语义目前只写在 `saga/engine.go` 的注释、`saga/migrations/saga.sql` 和 skill 文档里。来源是 Codex 的[评论](https://github.com/jinleili-zz/nsp-platform/pull/52#discussion_r4842249873)。
