# TaskQueue Inspector

`taskqueue` 的巡检能力被拆成四层接口，核心目标是让调用方只依赖稳定的公共抽象，同时允许不同 broker 后端按能力渐进实现。

当前仓库内只有 `asynqbroker.Inspector`，并且它实现了全部四层。

## 四层接口

### 1. `Inspector`

所有后端都应该实现的核心只读接口：

- `Queues(ctx)`
- `GetQueueStats(ctx, queue)`
- `ListWorkers(ctx)`
- `Close()`

### 2. `TaskReader`

任务级只读接口：

- `GetTaskInfo(ctx, queue, taskID)`
- `ListTasks(ctx, queue, state, opts)`

### 3. `TaskController`

任务级写操作接口：

- `DeleteTask`
- `RunTask`
- `ArchiveTask`
- `CancelTask`
- `BatchDeleteTasks`
- `BatchRunTasks`
- `BatchArchiveTasks`

### 4. `QueueController`

队列级操作接口：

- `PauseQueue`
- `UnpauseQueue`
- `DeleteQueue`

## 使用方式

```go
inspector := asynqbroker.NewInspector(asynq.RedisClientOpt{Addr: "127.0.0.1:6379"})
defer inspector.Close()

queues, err := inspector.Queues(ctx)
stats, err := inspector.GetQueueStats(ctx, "orders:high")
workers, err := inspector.ListWorkers(ctx)
```

可选能力通过接口断言获取：

```go
if tr, ok := inspector.(taskqueue.TaskReader); ok {
    detail, _ := tr.GetTaskInfo(ctx, "orders:high", "task-id")
    result, _ := tr.ListTasks(ctx, "orders:high", taskqueue.TaskStateFailed, nil)
    _ = detail
    _ = result
}

if tc, ok := inspector.(taskqueue.TaskController); ok {
    _ = tc.RunTask(ctx, "orders:high", "task-id")
}

if qc, ok := inspector.(taskqueue.QueueController); ok {
    _ = qc.PauseQueue(ctx, "orders:low")
}
```

## 数据模型

核心返回结构：

- `QueueStats`
- `TaskDetail`
- `TaskListResult`
- `WorkerInfo`

其中 `TaskDetail.Payload` 有一个明确约束：

- 返回的是业务原始 payload
- 不包含内部 trace envelope
- 调用方无需再自行解包 `_v/_tid/_rto/_meta`

这是当前 `asynqbroker.Inspector` 已保证的行为。

## 状态语义

统一状态枚举：

- `pending`
- `scheduled`
- `active`
- `retry`
- `failed`
- `completed`

在 asynq 适配中：

- `archived` 映射为 `failed`
- `aggregating` 视为 `pending`

## 错误

公共错误：

- `taskqueue.ErrQueueNotFound`
- `taskqueue.ErrTaskNotFound`

`asynqbroker.Inspector` 会尽量把后端私有错误转换成这两个公共错误，方便调用方统一处理。

## 当前实现说明

当前仓库内只有 `asynqbroker.Inspector`：

- 实现四层全部接口
- 支持队列暂停/恢复/删除
- 支持任务查询和批量操作
- 返回的 payload 已自动去 wrapper

仓库内不再提供 RocketMQ 的巡检实现。


## asynq 分页与操作范围

队列统计和列表总数均把分组内等待聚合的任务计入 pending。先分页读取普通 pending，再按分组名升序读取对应窗口。队列有并发写入时，跨页读取没有快照保证。

批量删除 pending 会继续处理分组，批量归档 pending 只覆盖普通任务。调用前已取消的请求不会发出命令。分阶段操作在阶段之间检查取消，已经发出的命令可能完成。分组或统计读取失败会返回错误。批量操作出错时请同时检查已完成数量。
