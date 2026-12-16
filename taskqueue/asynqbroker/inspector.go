// inspector.go - asynq 实现的 Inspector 接口
package asynqbroker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
)

// 编译期接口检查
var (
	_ taskqueue.Inspector       = (*Inspector)(nil)
	_ taskqueue.TaskReader      = (*Inspector)(nil)
	_ taskqueue.TaskController  = (*Inspector)(nil)
	_ taskqueue.QueueController = (*Inspector)(nil)
	_ asynqInspector            = (*asynq.Inspector)(nil)
)

// asynqInspector 抽象底层 *asynq.Inspector 的能力，便于在测试中进行故障注入。
type asynqInspector interface {
	Queues() ([]string, error)
	GetQueueInfo(queue string) (*asynq.QueueInfo, error)
	Servers() ([]*asynq.ServerInfo, error)
	Groups(queue string) ([]*asynq.GroupInfo, error)
	GetTaskInfo(queue, taskID string) (*asynq.TaskInfo, error)
	ListPendingTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListAggregatingTasks(queue, group string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListScheduledTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListActiveTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListRetryTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListArchivedTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	ListCompletedTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error)
	DeleteAllPendingTasks(queue string) (int, error)
	DeleteAllAggregatingTasks(queue, group string) (int, error)
	DeleteAllScheduledTasks(queue string) (int, error)
	DeleteAllRetryTasks(queue string) (int, error)
	DeleteAllArchivedTasks(queue string) (int, error)
	DeleteAllCompletedTasks(queue string) (int, error)
	RunAllScheduledTasks(queue string) (int, error)
	RunAllRetryTasks(queue string) (int, error)
	RunAllArchivedTasks(queue string) (int, error)
	ArchiveAllPendingTasks(queue string) (int, error)
	ArchiveAllScheduledTasks(queue string) (int, error)
	ArchiveAllRetryTasks(queue string) (int, error)
	DeleteTask(queue, taskID string) error
	RunTask(queue, taskID string) error
	ArchiveTask(queue, taskID string) error
	CancelProcessing(taskID string) error
	PauseQueue(queue string) error
	UnpauseQueue(queue string) error
	DeleteQueue(queue string, force bool) error
	Close() error
}

// Inspector 实现 taskqueue.Inspector 及其可选扩展接口。
// 内部持有 *asynq.Inspector，实现所有 4 层接口。
type Inspector struct {
	inner  asynqInspector
	log    logger.Logger
	mu     sync.Mutex
	closed bool
}

// NewInspector 创建 asynq 实现的 Inspector。
func NewInspector(opt asynq.RedisConnOpt) *Inspector {
	return NewInspectorWithConfig(opt, InspectorConfig{})
}

// NewInspectorWithConfig 创建带可选运行时 logger 配置的 asynq Inspector。
func NewInspectorWithConfig(opt asynq.RedisConnOpt, cfg InspectorConfig) *Inspector {
	return &Inspector{
		inner: asynq.NewInspector(opt),
		log:   resolveRuntimeLogger(cfg.Logger),
	}
}

// -----------------------------------------------------------------------------
// Inspector 核心接口实现
// -----------------------------------------------------------------------------

// Queues 返回所有队列名称列表。
func (i *Inspector) Queues(ctx context.Context) ([]string, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	queues, err := i.inner.Queues()
	if err != nil {
		i.log.ErrorContext(ctx, "failed to list queues", logger.FieldError, err)
		return nil, err
	}
	return queues, nil
}

// GetQueueStats 返回指定队列的实时统计快照。
// Pending 包含普通 pending 任务与聚合（aggregating）任务，与 ListTasks(TaskStatePending) 口径一致。
func (i *Inspector) GetQueueStats(ctx context.Context, queue string) (*taskqueue.QueueStats, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	info, err := i.inner.GetQueueInfo(queue)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to get queue stats",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return nil, wrapQueueErr(err)
	}

	return &taskqueue.QueueStats{
		Queue:     info.Queue,
		Pending:   info.Pending + info.Aggregating,
		Scheduled: info.Scheduled,
		Active:    info.Active,
		Retry:     info.Retry,
		Failed:    info.Archived,
		Completed: info.Completed,
		Paused:    info.Paused,
		Timestamp: time.Now(),
	}, nil
}

// ListWorkers 返回当前在线的 worker 实例信息。
func (i *Inspector) ListWorkers(ctx context.Context) ([]*taskqueue.WorkerInfo, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	servers, err := i.inner.Servers()
	if err != nil {
		i.log.ErrorContext(ctx, "failed to list worker servers", logger.FieldError, err)
		return nil, err
	}

	workers := make([]*taskqueue.WorkerInfo, 0, len(servers))
	for _, s := range servers {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if s == nil {
			continue
		}
		queues := make([]string, 0, len(s.Queues))
		for q := range s.Queues {
			queues = append(queues, q)
		}
		sort.Strings(queues)

		workers = append(workers, &taskqueue.WorkerInfo{
			ID:          s.ID,
			Host:        s.Host,
			PID:         s.PID,
			Queues:      queues,
			StartedAt:   s.Started,
			ActiveTasks: len(s.ActiveWorkers),
		})
	}
	return workers, nil
}

// Close 释放 Inspector 持有的连接资源。
func (i *Inspector) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.closed {
		return nil
	}
	i.closed = true
	return i.inner.Close()
}

// -----------------------------------------------------------------------------
// TaskReader 可选接口实现
// -----------------------------------------------------------------------------

// GetTaskInfo 查询指定任务的详细信息。
func (i *Inspector) GetTaskInfo(ctx context.Context, queue, taskID string) (*taskqueue.TaskDetail, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	info, err := i.inner.GetTaskInfo(queue, taskID)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to get task info",
			logger.FieldQueue, queue,
			logger.FieldTaskID, taskID,
			logger.FieldError, err,
		)
		if isTaskNotFoundErr(err) {
			return nil, taskqueue.ErrTaskNotFound
		}
		return nil, wrapQueueErr(err)
	}

	return convertTaskInfo(info), nil
}

// ListTasks 按状态分页列出任务。
// TaskStatePending 按“普通 pending（FIFO）在前、分组名升序的 aggregating 在后”的稳定顺序做全局分页，
// Total 与 GetQueueStats().Pending 使用相同口径；任一分组或统计读取失败都会显式返回错误。
func (i *Inspector) ListTasks(ctx context.Context, queue string, state taskqueue.TaskState, opts *taskqueue.ListOptions) (*taskqueue.TaskListResult, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	normalized := taskqueue.DefaultListOptions()
	if opts != nil {
		*normalized = *opts
	}
	normalized.Normalize()

	switch state {
	case taskqueue.TaskStatePending:
		info, err := i.inner.GetQueueInfo(queue)
		if err != nil {
			i.log.ErrorContext(ctx, "failed to get queue info for pending tasks",
				logger.FieldQueue, queue,
				logger.FieldError, err,
			)
			return nil, wrapQueueErr(err)
		}
		total := info.Pending + info.Aggregating
		if normalized.Page > 1 && normalized.Page-1 > math.MaxInt/normalized.PageSize {
			return &taskqueue.TaskListResult{Tasks: []*taskqueue.TaskDetail{}, Total: total}, nil
		}
		offset := (normalized.Page - 1) * normalized.PageSize
		tasks, err := i.listPendingWindow(ctx, queue, info, offset, normalized.PageSize)
		if err != nil {
			i.log.ErrorContext(ctx, "failed to list pending tasks",
				logger.FieldQueue, queue,
				logger.FieldError, err,
			)
			return nil, err
		}
		return &taskqueue.TaskListResult{Tasks: tasks, Total: total}, nil

	case taskqueue.TaskStateScheduled:
		return i.listSingleStateTasks(ctx, queue, normalized,
			i.inner.ListScheduledTasks,
			func(info *asynq.QueueInfo) int { return info.Scheduled })
	case taskqueue.TaskStateActive:
		return i.listSingleStateTasks(ctx, queue, normalized,
			i.inner.ListActiveTasks,
			func(info *asynq.QueueInfo) int { return info.Active })
	case taskqueue.TaskStateRetry:
		return i.listSingleStateTasks(ctx, queue, normalized,
			i.inner.ListRetryTasks,
			func(info *asynq.QueueInfo) int { return info.Retry })
	case taskqueue.TaskStateFailed:
		return i.listSingleStateTasks(ctx, queue, normalized,
			i.inner.ListArchivedTasks,
			func(info *asynq.QueueInfo) int { return info.Archived })
	case taskqueue.TaskStateCompleted:
		return i.listSingleStateTasks(ctx, queue, normalized,
			i.inner.ListCompletedTasks,
			func(info *asynq.QueueInfo) int { return info.Completed })

	default:
		return &taskqueue.TaskListResult{Tasks: []*taskqueue.TaskDetail{}, Total: 0}, nil
	}
}

func (i *Inspector) listSingleStateTasks(
	ctx context.Context,
	queue string,
	opts *taskqueue.ListOptions,
	listFn func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error),
	totalFn func(*asynq.QueueInfo) int,
) (*taskqueue.TaskListResult, error) {
	infos, err := listFn(queue, asynq.PageSize(opts.PageSize), asynq.Page(opts.Page))
	if err != nil {
		i.log.ErrorContext(ctx, "failed to list tasks",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return nil, wrapQueueErr(err)
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	info, err := i.inner.GetQueueInfo(queue)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to get queue info for task list total",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return nil, wrapQueueErr(err)
	}

	tasks := make([]*taskqueue.TaskDetail, 0, len(infos))
	for _, t := range infos {
		if detail := convertTaskInfo(t); detail != nil {
			tasks = append(tasks, detail)
		}
	}
	return &taskqueue.TaskListResult{
		Tasks: tasks,
		Total: totalFn(info),
	}, nil
}

// listPendingWindow 按全局偏移量 [offset, offset+limit) 只读取覆盖该窗口的分页数据，
// 不会把全部 pending 或 aggregating 任务载入内存。
func (i *Inspector) listPendingWindow(ctx context.Context, queue string, info *asynq.QueueInfo, offset, limit int) ([]*taskqueue.TaskDetail, error) {
	tasks := make([]*taskqueue.TaskDetail, 0, limit)
	if limit <= 0 || offset >= info.Pending+info.Aggregating {
		return tasks, nil
	}

	remainingOffset := offset
	remainingLimit := limit

	if info.Pending > 0 {
		if remainingOffset >= info.Pending {
			remainingOffset -= info.Pending
		} else {
			got, err := collectTaskWindow(ctx, remainingOffset, remainingLimit, info.Pending,
				func(page, pageSize int) ([]*asynq.TaskInfo, error) {
					return i.inner.ListPendingTasks(queue, asynq.PageSize(pageSize), asynq.Page(page))
				})
			if err != nil {
				return nil, wrapQueueErr(err)
			}
			tasks = append(tasks, got...)
			remainingLimit -= len(got)
			remainingOffset = 0
			if remainingLimit <= 0 {
				return tasks, nil
			}
		}
	}

	if info.Aggregating > 0 {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		groups, err := i.inner.Groups(queue)
		if err != nil {
			return nil, wrapQueueErr(err)
		}
		sortGroups(groups)

		for _, g := range groups {
			if g == nil || g.Size <= 0 {
				continue
			}
			if err := checkContext(ctx); err != nil {
				return nil, err
			}
			if remainingOffset >= g.Size {
				remainingOffset -= g.Size
				continue
			}
			group := g.Group
			got, err := collectTaskWindow(ctx, remainingOffset, remainingLimit, g.Size,
				func(page, pageSize int) ([]*asynq.TaskInfo, error) {
					return i.inner.ListAggregatingTasks(queue, group, asynq.PageSize(pageSize), asynq.Page(page))
				})
			if err != nil {
				return nil, wrapGroupErr(queue, group, err)
			}
			tasks = append(tasks, got...)
			remainingLimit -= len(got)
			remainingOffset = 0
			if remainingLimit <= 0 {
				break
			}
		}
	}

	return tasks, nil
}

// collectTaskWindow 从单个有序数据源（pending 列表或单个分组的 zset）中按有界分块读取 [offset, offset+limit)。
func collectTaskWindow(
	ctx context.Context,
	offset, limit, sourceSize int,
	fetch func(page, pageSize int) ([]*asynq.TaskInfo, error),
) ([]*taskqueue.TaskDetail, error) {
	out := make([]*taskqueue.TaskDetail, 0, limit)
	if limit <= 0 || sourceSize <= 0 || offset >= sourceSize {
		return out, nil
	}

	chunkSize := limit
	if chunkSize > sourceSize {
		chunkSize = sourceSize
	}
	end := offset + limit
	if end < 0 || end > sourceSize {
		end = sourceSize
	}
	firstPage := offset / chunkSize
	lastPage := (end - 1) / chunkSize

	for p := firstPage; p <= lastPage; p++ {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		items, err := fetch(p+1, chunkSize)
		if err != nil {
			return nil, err
		}

		start := offset - p*chunkSize
		if start < 0 {
			start = 0
		}
		if start > len(items) {
			start = len(items)
		}
		stop := end - p*chunkSize
		if stop > len(items) {
			stop = len(items)
		}
		if stop < start {
			stop = start
		}
		for _, item := range items[start:stop] {
			if detail := convertTaskInfo(item); detail != nil {
				out = append(out, detail)
			}
		}
		if len(items) < chunkSize {
			break
		}
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// TaskController 可选接口实现
// -----------------------------------------------------------------------------

// DeleteTask 删除指定任务。
func (i *Inspector) DeleteTask(ctx context.Context, queue, taskID string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.DeleteTask(queue, taskID)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to delete task",
			logger.FieldQueue, queue,
			logger.FieldTaskID, taskID,
			logger.FieldError, err,
		)
		if isTaskNotFoundErr(err) {
			return taskqueue.ErrTaskNotFound
		}
		return wrapQueueErr(err)
	}
	return nil
}

// RunTask 将任务立即提升为 pending。
func (i *Inspector) RunTask(ctx context.Context, queue, taskID string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.RunTask(queue, taskID)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to run task immediately",
			logger.FieldQueue, queue,
			logger.FieldTaskID, taskID,
			logger.FieldError, err,
		)
		if isTaskNotFoundErr(err) {
			return taskqueue.ErrTaskNotFound
		}
		return wrapQueueErr(err)
	}
	return nil
}

// ArchiveTask 将任务移入死信。
func (i *Inspector) ArchiveTask(ctx context.Context, queue, taskID string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.ArchiveTask(queue, taskID)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to archive task",
			logger.FieldQueue, queue,
			logger.FieldTaskID, taskID,
			logger.FieldError, err,
		)
		if isTaskNotFoundErr(err) {
			return taskqueue.ErrTaskNotFound
		}
		return wrapQueueErr(err)
	}
	return nil
}

// CancelTask 向正在执行的任务发送取消信号。
func (i *Inspector) CancelTask(ctx context.Context, taskID string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.CancelProcessing(taskID)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to cancel active task",
			logger.FieldTaskID, taskID,
			logger.FieldError, err,
		)
	}
	return err
}

// BatchDeleteTasks 批量删除指定状态的所有任务，返回已删除数量和错误。
// TaskStatePending 会依次删除普通 pending 与各分组的 aggregating 任务，并在每个阶段前检查 ctx。
func (i *Inspector) BatchDeleteTasks(ctx context.Context, queue string, state taskqueue.TaskState) (int, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}

	var count int
	var err error

	switch state {
	case taskqueue.TaskStatePending:
		return i.deletePending(ctx, queue)
	case taskqueue.TaskStateScheduled:
		count, err = i.inner.DeleteAllScheduledTasks(queue)
	case taskqueue.TaskStateRetry:
		count, err = i.inner.DeleteAllRetryTasks(queue)
	case taskqueue.TaskStateFailed:
		count, err = i.inner.DeleteAllArchivedTasks(queue)
	case taskqueue.TaskStateCompleted:
		count, err = i.inner.DeleteAllCompletedTasks(queue)
	default:
		return 0, nil
	}

	if err != nil {
		i.log.ErrorContext(ctx, "failed to batch delete tasks",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return count, wrapQueueErr(err)
	}
	return count, nil
}

// BatchRunTasks 批量将指定状态的所有任务提升为 pending，返回已操作数量和错误。
func (i *Inspector) BatchRunTasks(ctx context.Context, queue string, state taskqueue.TaskState) (int, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}

	var count int
	var err error

	switch state {
	case taskqueue.TaskStateScheduled:
		count, err = i.inner.RunAllScheduledTasks(queue)
	case taskqueue.TaskStateRetry:
		count, err = i.inner.RunAllRetryTasks(queue)
	case taskqueue.TaskStateFailed:
		count, err = i.inner.RunAllArchivedTasks(queue)
	default:
		return 0, nil
	}

	if err != nil {
		i.log.ErrorContext(ctx, "failed to batch run tasks",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return count, wrapQueueErr(err)
	}
	return count, nil
}

// BatchArchiveTasks 批量将指定状态的所有任务归档，返回已操作数量和错误。
// TaskStatePending 仅归档普通 pending，保留分组中的任务。
func (i *Inspector) BatchArchiveTasks(ctx context.Context, queue string, state taskqueue.TaskState) (int, error) {
	if err := checkContext(ctx); err != nil {
		return 0, err
	}

	var count int
	var err error

	switch state {
	case taskqueue.TaskStatePending:
		count, err = i.inner.ArchiveAllPendingTasks(queue)
	case taskqueue.TaskStateScheduled:
		count, err = i.inner.ArchiveAllScheduledTasks(queue)
	case taskqueue.TaskStateRetry:
		count, err = i.inner.ArchiveAllRetryTasks(queue)
	default:
		return 0, nil
	}

	if err != nil {
		i.log.ErrorContext(ctx, "failed to batch archive tasks",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return count, wrapQueueErr(err)
	}
	return count, nil
}

func (i *Inspector) deletePending(ctx context.Context, queue string) (int, error) {
	total := 0
	if err := checkContext(ctx); err != nil {
		return 0, err
	}

	n, err := i.inner.DeleteAllPendingTasks(queue)
	total += n
	if err != nil {
		i.log.ErrorContext(ctx, "failed to batch delete pending tasks",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return total, wrapQueueErr(err)
	}

	if err := checkContext(ctx); err != nil {
		return total, err
	}
	groups, err := i.inner.Groups(queue)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to list groups for batch delete",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return total, wrapQueueErr(err)
	}
	sortGroups(groups)

	for _, g := range groups {
		if g == nil {
			continue
		}
		if err := checkContext(ctx); err != nil {
			return total, err
		}
		n, err := i.inner.DeleteAllAggregatingTasks(queue, g.Group)
		total += n
		if err != nil {
			i.log.ErrorContext(ctx, "failed to batch delete aggregating tasks",
				logger.FieldQueue, queue,
				"group", g.Group,
				logger.FieldError, err,
			)
			return total, wrapGroupErr(queue, g.Group, err)
		}
	}
	return total, nil
}

// -----------------------------------------------------------------------------
// QueueController 可选接口实现
// -----------------------------------------------------------------------------

// PauseQueue 暂停队列。
func (i *Inspector) PauseQueue(ctx context.Context, queue string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.PauseQueue(queue)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to pause queue",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return wrapQueueErr(err)
	}
	return nil
}

// UnpauseQueue 恢复队列。
func (i *Inspector) UnpauseQueue(ctx context.Context, queue string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.UnpauseQueue(queue)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to unpause queue",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return wrapQueueErr(err)
	}
	return nil
}

// DeleteQueue 删除队列。
func (i *Inspector) DeleteQueue(ctx context.Context, queue string, force bool) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	err := i.inner.DeleteQueue(queue, force)
	if err != nil {
		i.log.ErrorContext(ctx, "failed to delete queue",
			logger.FieldQueue, queue,
			logger.FieldError, err,
		)
		return wrapQueueErr(err)
	}
	return nil
}

// -----------------------------------------------------------------------------
// 辅助函数
// -----------------------------------------------------------------------------

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func sortGroups(groups []*asynq.GroupInfo) {
	sort.Slice(groups, func(a, b int) bool {
		if groups[a] == nil {
			return false
		}
		if groups[b] == nil {
			return true
		}
		return groups[a].Group < groups[b].Group
	})
}

// convertTaskInfo 将 asynq.TaskInfo 转换为 taskqueue.TaskDetail。
func convertTaskInfo(info *asynq.TaskInfo) *taskqueue.TaskDetail {
	if info == nil {
		return nil
	}
	detail := &taskqueue.TaskDetail{
		ID:        info.ID,
		Queue:     info.Queue,
		Type:      info.Type,
		State:     convertState(info.State),
		MaxRetry:  info.MaxRetry,
		Retried:   info.Retried,
		LastError: info.LastErr,
	}

	// NextProcessAt
	if !info.NextProcessAt.IsZero() {
		t := info.NextProcessAt
		detail.NextProcessAt = &t
	}

	// CompletedAt
	if !info.CompletedAt.IsZero() {
		t := info.CompletedAt
		detail.CompletedAt = &t
	}

	// Payload: 去除 trace envelope，返回纯业务数据
	payload, _, _, _ := unwrapEnvelope(info.Payload)
	detail.Payload = payload

	return detail
}

// convertState 将 asynq.TaskState 转换为 taskqueue.TaskState。
func convertState(s asynq.TaskState) taskqueue.TaskState {
	switch s {
	case asynq.TaskStatePending:
		return taskqueue.TaskStatePending
	case asynq.TaskStateScheduled:
		return taskqueue.TaskStateScheduled
	case asynq.TaskStateActive:
		return taskqueue.TaskStateActive
	case asynq.TaskStateRetry:
		return taskqueue.TaskStateRetry
	case asynq.TaskStateArchived:
		return taskqueue.TaskStateFailed
	case asynq.TaskStateCompleted:
		return taskqueue.TaskStateCompleted
	case asynq.TaskStateAggregating:
		// aggregating 从业务视角属于待处理
		return taskqueue.TaskStatePending
	default:
		return taskqueue.TaskStatePending
	}
}

// isQueueNotFoundErr 检查是否为队列不存在错误。
// asynq v0.26.0 的 GetQueueInfo 直接返回内部 *errors.QueueNotFoundError，
// 而未像 List 系列方法那样映射为导出的 asynq.ErrQueueNotFound，这里按确切类型一并识别。
func isQueueNotFoundErr(err error) bool {
	for err != nil {
		if errors.Is(err, asynq.ErrQueueNotFound) {
			return true
		}
		t := reflect.TypeOf(err)
		if t != nil && t.Kind() == reflect.Pointer &&
			t.Elem().Name() == "QueueNotFoundError" &&
			t.Elem().PkgPath() == "github.com/hibiken/asynq/internal/errors" {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

// isTaskNotFoundErr 检查是否为任务不存在错误。
func isTaskNotFoundErr(err error) bool {
	return errors.Is(err, asynq.ErrTaskNotFound)
}

// wrapQueueErr 包装队列相关错误。
func wrapQueueErr(err error) error {
	if isQueueNotFoundErr(err) {
		return taskqueue.ErrQueueNotFound
	}
	return err
}

// wrapGroupErr 保留底层错误及分组信息。
func wrapGroupErr(queue, group string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("queue %q group %q: %w", queue, group, wrapQueueErr(err))
}
