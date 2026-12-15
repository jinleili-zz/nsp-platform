package asynqbroker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/logger"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
)

type hookInspector struct {
	asynqInspector
	before func(method string, args ...string) error
	after  func(method string, args ...string)

	mu    sync.Mutex
	calls []string
}

func (h *hookInspector) record(method string, args ...string) error {
	h.mu.Lock()
	h.calls = append(h.calls, method+"("+strings.Join(args, ",")+")")
	h.mu.Unlock()
	if h.before != nil {
		return h.before(method, args...)
	}
	return nil
}

func (h *hookInspector) done(method string, args ...string) {
	if h.after != nil {
		h.after(method, args...)
	}
}

func (h *hookInspector) callLog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

func (h *hookInspector) GetQueueInfo(queue string) (*asynq.QueueInfo, error) {
	if err := h.record("GetQueueInfo", queue); err != nil {
		return nil, err
	}
	info, err := h.asynqInspector.GetQueueInfo(queue)
	h.done("GetQueueInfo", queue)
	return info, err
}

func (h *hookInspector) Groups(queue string) ([]*asynq.GroupInfo, error) {
	if err := h.record("Groups", queue); err != nil {
		return nil, err
	}
	groups, err := h.asynqInspector.Groups(queue)
	h.done("Groups", queue)
	return groups, err
}

func (h *hookInspector) ListPendingTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	if err := h.record("ListPendingTasks", queue, fmt.Sprint(opts)); err != nil {
		return nil, err
	}
	tasks, err := h.asynqInspector.ListPendingTasks(queue, opts...)
	h.done("ListPendingTasks", queue)
	return tasks, err
}

func (h *hookInspector) ListAggregatingTasks(queue, group string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	if err := h.record("ListAggregatingTasks", queue, group, fmt.Sprint(opts)); err != nil {
		return nil, err
	}
	tasks, err := h.asynqInspector.ListAggregatingTasks(queue, group, opts...)
	h.done("ListAggregatingTasks", queue, group)
	return tasks, err
}

func (h *hookInspector) ListScheduledTasks(queue string, opts ...asynq.ListOption) ([]*asynq.TaskInfo, error) {
	if err := h.record("ListScheduledTasks", queue, fmt.Sprint(opts)); err != nil {
		return nil, err
	}
	tasks, err := h.asynqInspector.ListScheduledTasks(queue, opts...)
	h.done("ListScheduledTasks", queue)
	return tasks, err
}

func (h *hookInspector) DeleteAllPendingTasks(queue string) (int, error) {
	if err := h.record("DeleteAllPendingTasks", queue); err != nil {
		return 0, err
	}
	n, err := h.asynqInspector.DeleteAllPendingTasks(queue)
	h.done("DeleteAllPendingTasks", queue)
	return n, err
}

func (h *hookInspector) DeleteAllAggregatingTasks(queue, group string) (int, error) {
	if err := h.record("DeleteAllAggregatingTasks", queue, group); err != nil {
		return 0, err
	}
	n, err := h.asynqInspector.DeleteAllAggregatingTasks(queue, group)
	h.done("DeleteAllAggregatingTasks", queue, group)
	return n, err
}

func (h *hookInspector) DeleteAllScheduledTasks(queue string) (int, error) {
	if err := h.record("DeleteAllScheduledTasks", queue); err != nil {
		return 0, err
	}
	return h.asynqInspector.DeleteAllScheduledTasks(queue)
}

func (h *hookInspector) ArchiveAllScheduledTasks(queue string) (int, error) {
	if err := h.record("ArchiveAllScheduledTasks", queue); err != nil {
		return 0, err
	}
	return h.asynqInspector.ArchiveAllScheduledTasks(queue)
}

func (h *hookInspector) RunAllScheduledTasks(queue string) (int, error) {
	if err := h.record("RunAllScheduledTasks", queue); err != nil {
		return 0, err
	}
	return h.asynqInspector.RunAllScheduledTasks(queue)
}

func newHookedInspector(t *testing.T, opt asynq.RedisConnOpt) (*Inspector, *hookInspector) {
	t.Helper()
	base := newInspectorForTest(t, opt)
	hook := &hookInspector{asynqInspector: base.inner}
	base.inner = hook
	return base, hook
}

func TestInspectorPendingGlobalPaginationAndStats(t *testing.T) {
	_, opt := newMiniredis(t)
	client := newAsynqClient(t, opt)
	inspector := newInspectorForTest(t, opt)
	ctx := context.Background()

	var wantIDs []string
	for _, id := range []string{"p-01", "p-02", "p-03"} {
		enqueueTask(t, client, "q", "job", []byte(`{"id":"`+id+`"}`), asynq.TaskID(id))
		wantIDs = append(wantIDs, id)
	}
	// Enqueue groups out of alphabetical order; within each group IDs are ascending
	// so ZRANGE (score, member) order is deterministic.
	for _, g := range []string{"g-c", "g-a", "g-b"} {
		prefix := strings.TrimPrefix(g, "g-")
		for _, n := range []string{"1", "2"} {
			id := prefix + "-" + n
			enqueueTask(t, client, "q", "job", []byte(`{"id":"`+id+`"}`), asynq.TaskID(id), asynq.Group(g))
			wantIDs = append(wantIDs, id)
		}
	}
	// wantIDs currently has groups in enqueue order; reorder group segment by sorted group name.
	wantIDs = []string{"p-01", "p-02", "p-03", "a-1", "a-2", "b-1", "b-2", "c-1", "c-2"}

	stats, err := inspector.GetQueueStats(ctx, "q")
	if err != nil {
		t.Fatalf("GetQueueStats() error = %v", err)
	}
	if stats.Pending != len(wantIDs) {
		t.Fatalf("GetQueueStats().Pending = %d, want %d", stats.Pending, len(wantIDs))
	}

	for _, pageSize := range []int{1, 2, 3, 4, 5, 100} {
		t.Run(fmt.Sprintf("page_size_%d", pageSize), func(t *testing.T) {
			var gotIDs []string
			pages := (len(wantIDs) + pageSize - 1) / pageSize
			for page := 1; page <= pages; page++ {
				res, err := inspector.ListTasks(ctx, "q", taskqueue.TaskStatePending, &taskqueue.ListOptions{Page: page, PageSize: pageSize})
				if err != nil {
					t.Fatalf("ListTasks(page=%d) error = %v", page, err)
				}
				if res.Total != len(wantIDs) {
					t.Fatalf("ListTasks(page=%d).Total = %d, want %d", page, res.Total, len(wantIDs))
				}
				if len(res.Tasks) > pageSize {
					t.Fatalf("ListTasks(page=%d) len = %d, exceeds page size %d", page, len(res.Tasks), pageSize)
				}
				for _, task := range res.Tasks {
					if task.State != taskqueue.TaskStatePending {
						t.Fatalf("task %s state = %q, want pending", task.ID, task.State)
					}
					gotIDs = append(gotIDs, task.ID)
				}
			}
			if !reflect.DeepEqual(gotIDs, wantIDs) {
				t.Fatalf("paginated IDs = %v, want %v", gotIDs, wantIDs)
			}
		})
	}

	emptyPage, err := inspector.ListTasks(ctx, "q", taskqueue.TaskStatePending, &taskqueue.ListOptions{Page: 99, PageSize: 5})
	if err != nil || len(emptyPage.Tasks) != 0 || emptyPage.Total != len(wantIDs) {
		t.Fatalf("out-of-range page = (%+v, %v)", emptyPage, err)
	}

	hugePage, err := inspector.ListTasks(ctx, "q", taskqueue.TaskStatePending, &taskqueue.ListOptions{Page: math.MaxInt, PageSize: 100})
	if err != nil || len(hugePage.Tasks) != 0 || hugePage.Total != len(wantIDs) {
		t.Fatalf("huge page = (%+v, %v)", hugePage, err)
	}

	opts := &taskqueue.ListOptions{Page: 1, PageSize: 2}
	if _, err := inspector.ListTasks(ctx, "q", taskqueue.TaskStatePending, opts); err != nil {
		t.Fatalf("ListTasks() error = %v", err)
	}
	if opts.Page != 1 || opts.PageSize != 2 {
		t.Fatalf("ListTasks mutated caller opts: %+v", opts)
	}
}

func TestInspectorPendingPaginationReadsOnlyRequestedWindow(t *testing.T) {
	_, opt := newMiniredis(t)
	client := newAsynqClient(t, opt)
	inspector, hook := newHookedInspector(t, opt)
	ctx := context.Background()

	for i := 0; i < 250; i++ {
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID(fmt.Sprintf("p-%03d", i)))
	}
	for g := 0; g < 5; g++ {
		group := fmt.Sprintf("g%d", g)
		for j := 0; j < 100; j++ {
			enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID(fmt.Sprintf("%s-%03d", group, j)), asynq.Group(group))
		}
	}

	res, err := inspector.ListTasks(ctx, "q", taskqueue.TaskStatePending, &taskqueue.ListOptions{Page: 1, PageSize: 10})
	if err != nil || len(res.Tasks) != 10 || res.Total != 750 {
		t.Fatalf("page 1 = (len=%d, total=%d, err=%v)", len(res.Tasks), res.Total, err)
	}
	for _, call := range hook.callLog() {
		if strings.HasPrefix(call, "ListAggregatingTasks") {
			t.Fatalf("page 1 within pending list should not read groups, got call %s", call)
		}
	}

	hook.mu.Lock()
	hook.calls = nil
	hook.mu.Unlock()

	// Page 26 starts exactly at the first aggregating group (offset 250).
	res, err = inspector.ListTasks(ctx, "q", taskqueue.TaskStatePending, &taskqueue.ListOptions{Page: 26, PageSize: 10})
	if err != nil || len(res.Tasks) != 10 || res.Tasks[0].ID != "g0-000" {
		t.Fatalf("page 26 = (tasks=%v, err=%v)", res, err)
	}
	calls := hook.callLog()
	for _, call := range calls {
		if strings.HasPrefix(call, "ListPendingTasks") {
			t.Fatalf("page 26 beyond pending list should not read pending tasks, got %s", call)
		}
		if strings.HasPrefix(call, "ListAggregatingTasks(q,g1") || strings.HasPrefix(call, "ListAggregatingTasks(q,g2") {
			t.Fatalf("page 26 should not load later groups, got %s", call)
		}
	}
}

func TestInspectorPreCancelledContextDoesNotMutateQueue(t *testing.T) {
	_, opt := newMiniredis(t)
	client := newAsynqClient(t, opt)
	inspector := newInspectorForTest(t, opt)
	ctx := context.Background()

	pending := enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("pending-1"))
	scheduled := enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("scheduled-1"), asynq.ProcessIn(time.Hour))
	agg := enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("agg-1"), asynq.Group("g1"))

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	checks := []struct {
		name string
		fn   func() error
	}{
		{"Queues", func() error { _, err := inspector.Queues(cancelledCtx); return err }},
		{"GetQueueStats", func() error { _, err := inspector.GetQueueStats(cancelledCtx, "q"); return err }},
		{"ListWorkers", func() error { _, err := inspector.ListWorkers(cancelledCtx); return err }},
		{"GetTaskInfo", func() error { _, err := inspector.GetTaskInfo(cancelledCtx, "q", pending.ID); return err }},
		{"ListTasks", func() error {
			_, err := inspector.ListTasks(cancelledCtx, "q", taskqueue.TaskStatePending, nil)
			return err
		}},
		{"DeleteTask", func() error { return inspector.DeleteTask(cancelledCtx, "q", pending.ID) }},
		{"RunTask", func() error { return inspector.RunTask(cancelledCtx, "q", scheduled.ID) }},
		{"ArchiveTask", func() error { return inspector.ArchiveTask(cancelledCtx, "q", pending.ID) }},
		{"CancelTask", func() error { return inspector.CancelTask(cancelledCtx, pending.ID) }},
		{"BatchDeleteTasks/pending", func() error {
			n, err := inspector.BatchDeleteTasks(cancelledCtx, "q", taskqueue.TaskStatePending)
			if n != 0 {
				t.Errorf("count=%d, want 0", n)
			}
			return err
		}},
		{"BatchDeleteTasks/scheduled", func() error {
			_, err := inspector.BatchDeleteTasks(cancelledCtx, "q", taskqueue.TaskStateScheduled)
			return err
		}},
		{"BatchRunTasks/scheduled", func() error {
			_, err := inspector.BatchRunTasks(cancelledCtx, "q", taskqueue.TaskStateScheduled)
			return err
		}},
		{"BatchArchiveTasks/pending", func() error {
			n, err := inspector.BatchArchiveTasks(cancelledCtx, "q", taskqueue.TaskStatePending)
			if n != 0 {
				t.Errorf("count=%d, want 0", n)
			}
			return err
		}},
		{"BatchArchiveTasks/scheduled", func() error {
			_, err := inspector.BatchArchiveTasks(cancelledCtx, "q", taskqueue.TaskStateScheduled)
			return err
		}},
		{"PauseQueue", func() error { return inspector.PauseQueue(cancelledCtx, "q") }},
		{"UnpauseQueue", func() error { return inspector.UnpauseQueue(cancelledCtx, "q") }},
		{"DeleteQueue", func() error { return inspector.DeleteQueue(cancelledCtx, "q", true) }},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		})
	}

	stats, err := inspector.GetQueueStats(ctx, "q")
	if err != nil {
		t.Fatalf("GetQueueStats() error = %v", err)
	}
	if stats.Pending != 2 || stats.Scheduled != 1 || stats.Failed != 0 || stats.Paused {
		t.Fatalf("queue was modified by pre-cancelled calls: %+v", stats)
	}
	for _, id := range []string{pending.ID, scheduled.ID, agg.ID} {
		if _, err := inspector.GetTaskInfo(ctx, "q", id); err != nil {
			t.Fatalf("task %s should still exist: %v", id, err)
		}
	}
}

func TestInspectorBatchChecksContextBetweenStages(t *testing.T) {
	t.Run("cancel after pending delete stops before aggregating groups", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("p1"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("a1"), asynq.Group("ga"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("b1"), asynq.Group("gb"))

		hook.after = func(method string, _ ...string) {
			if method == "DeleteAllPendingTasks" {
				cancel()
			}
		}

		n, err := inspector.BatchDeleteTasks(ctx, "q", taskqueue.TaskStatePending)
		if n != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("BatchDeleteTasks = (%d, %v), want (1, context.Canceled)", n, err)
		}
		stats, err := inspector.GetQueueStats(context.Background(), "q")
		if err != nil || stats.Pending != 2 {
			t.Fatalf("aggregating tasks should remain untouched, stats=%+v err=%v", stats, err)
		}
	})

}

func TestInspectorListTasksReportsPartialFailures(t *testing.T) {
	injected := errors.New("injected backend failure")

	t.Run("second group list failure", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("p1"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("a1"), asynq.Group("ga"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("b1"), asynq.Group("gb"))

		hook.before = func(method string, args ...string) error {
			if method == "ListAggregatingTasks" && args[1] == "gb" {
				return injected
			}
			return nil
		}

		res, err := inspector.ListTasks(context.Background(), "q", taskqueue.TaskStatePending, &taskqueue.ListOptions{Page: 1, PageSize: 10})
		if !errors.Is(err, injected) || !strings.Contains(err.Error(), "gb") {
			t.Fatalf("ListTasks = (%v, %v), want error mentioning group gb and wrapping injected error", res, err)
		}
	})

	t.Run("groups enumeration failure", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("a1"), asynq.Group("ga"))
		hook.before = func(method string, _ ...string) error {
			if method == "Groups" {
				return injected
			}
			return nil
		}

		res, err := inspector.ListTasks(context.Background(), "q", taskqueue.TaskStatePending, nil)
		if res != nil || !errors.Is(err, injected) {
			t.Fatalf("ListTasks = (%v, %v), want nil result and injected error", res, err)
		}
	})

	t.Run("queue stats failure after listing single state", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("s1"), asynq.ProcessIn(time.Hour))
		listed := false
		hook.after = func(method string, _ ...string) {
			if method == "ListScheduledTasks" {
				listed = true
			}
		}
		hook.before = func(method string, _ ...string) error {
			if method == "GetQueueInfo" && listed {
				return injected
			}
			return nil
		}

		res, err := inspector.ListTasks(context.Background(), "q", taskqueue.TaskStateScheduled, nil)
		if res != nil || !errors.Is(err, injected) {
			t.Fatalf("ListTasks = (%+v, %v), want nil result and stats error instead of non-empty tasks with zero total", res, err)
		}
	})
}

func TestInspectorBatchOperationsPreservePartialCountsAndErrors(t *testing.T) {
	injected := errors.New("injected group failure")

	t.Run("batch delete second group failure", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("p1"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("p2"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("a1"), asynq.Group("ga"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("b1"), asynq.Group("gb"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("b2"), asynq.Group("gb"))

		hook.before = func(method string, args ...string) error {
			if method == "DeleteAllAggregatingTasks" && args[1] == "gb" {
				return injected
			}
			return nil
		}

		n, err := inspector.BatchDeleteTasks(context.Background(), "q", taskqueue.TaskStatePending)
		if n != 3 || !errors.Is(err, injected) || !strings.Contains(err.Error(), "gb") {
			t.Fatalf("BatchDeleteTasks = (%d, %v), want (3, error mentioning gb)", n, err)
		}
		stats, err := inspector.GetQueueStats(context.Background(), "q")
		if err != nil || stats.Pending != 2 {
			t.Fatalf("group gb should remain with 2 tasks, stats=%+v err=%v", stats, err)
		}
	})

	t.Run("batch delete groups enumeration failure preserves pending count", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("p1"))
		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("a1"), asynq.Group("ga"))
		hook.before = func(method string, _ ...string) error {
			if method == "Groups" {
				return injected
			}
			return nil
		}

		n, err := inspector.BatchDeleteTasks(context.Background(), "q", taskqueue.TaskStatePending)
		if n != 1 || !errors.Is(err, injected) {
			t.Fatalf("BatchDeleteTasks = (%d, %v), want (1, injected error)", n, err)
		}
	})

	t.Run("pending archive preserves grouped tasks", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector := newInspectorForTest(t, opt)
		enqueueTask(t, client, "q", "job", nil)
		enqueueTask(t, client, "q", "job", nil, asynq.Group("ga"))
		n, err := inspector.BatchArchiveTasks(context.Background(), "q", taskqueue.TaskStatePending)
		if n != 1 || err != nil {
			t.Fatalf("archive: %d, %v", n, err)
		}
		stats, err := inspector.GetQueueStats(context.Background(), "q")
		if err != nil || stats.Pending != 1 || stats.Failed != 1 {
			t.Fatalf("stats: %+v, %v", stats, err)
		}
	})
	t.Run("single state batch partial count is preserved", func(t *testing.T) {
		_, opt := newMiniredis(t)
		client := newAsynqClient(t, opt)
		inspector, hook := newHookedInspector(t, opt)

		enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("s1"), asynq.ProcessIn(time.Hour))
		hook.before = func(method string, _ ...string) error {
			if method == "DeleteAllScheduledTasks" || method == "ArchiveAllScheduledTasks" || method == "RunAllScheduledTasks" {
				return injected
			}
			return nil
		}

		if n, err := inspector.BatchDeleteTasks(context.Background(), "q", taskqueue.TaskStateScheduled); n != 0 || !errors.Is(err, injected) {
			t.Fatalf("BatchDeleteTasks = (%d, %v)", n, err)
		}
		if n, err := inspector.BatchArchiveTasks(context.Background(), "q", taskqueue.TaskStateScheduled); n != 0 || !errors.Is(err, injected) {
			t.Fatalf("BatchArchiveTasks = (%d, %v)", n, err)
		}
		if n, err := inspector.BatchRunTasks(context.Background(), "q", taskqueue.TaskStateScheduled); n != 0 || !errors.Is(err, injected) {
			t.Fatalf("BatchRunTasks = (%d, %v)", n, err)
		}

		rawHook := &partialCountInspector{asynqInspector: inspector.inner.(*hookInspector).asynqInspector}
		inspector.inner = rawHook
		if n, err := inspector.BatchDeleteTasks(context.Background(), "q", taskqueue.TaskStateScheduled); n != 3 || !errors.Is(err, errPartialBatch) {
			t.Fatalf("BatchDeleteTasks partial = (%d, %v), want (3, errPartialBatch)", n, err)
		}
		if n, err := inspector.BatchArchiveTasks(context.Background(), "q", taskqueue.TaskStateScheduled); n != 2 || !errors.Is(err, errPartialBatch) {
			t.Fatalf("BatchArchiveTasks partial = (%d, %v), want (2, errPartialBatch)", n, err)
		}
		if n, err := inspector.BatchRunTasks(context.Background(), "q", taskqueue.TaskStateScheduled); n != 1 || !errors.Is(err, errPartialBatch) {
			t.Fatalf("BatchRunTasks partial = (%d, %v), want (1, errPartialBatch)", n, err)
		}
	})
}

var errPartialBatch = errors.New("partial batch failure")

type partialCountInspector struct {
	asynqInspector
}

func (partialCountInspector) DeleteAllScheduledTasks(string) (int, error) {
	return 3, fmt.Errorf("delete scheduled: %w", errPartialBatch)
}
func (partialCountInspector) ArchiveAllScheduledTasks(string) (int, error) {
	return 2, fmt.Errorf("archive scheduled: %w", errPartialBatch)
}
func (partialCountInspector) RunAllScheduledTasks(string) (int, error) {
	return 1, fmt.Errorf("run scheduled: %w", errPartialBatch)
}

func TestInspectorRealRedisFailureIsNotIgnored(t *testing.T) {
	mr, opt := newMiniredis(t)
	client := newAsynqClient(t, opt)
	inspector := NewInspectorWithConfig(opt, InspectorConfig{Logger: logger.GetLogger()})
	t.Cleanup(func() { _ = inspector.Close() })

	enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("a1"), asynq.Group("ga"))
	enqueueTask(t, client, "q", "job", []byte(`{}`), asynq.TaskID("s1"), asynq.ProcessIn(time.Hour))

	mr.SetError("ERR injected redis outage")
	if _, err := inspector.ListTasks(context.Background(), "q", taskqueue.TaskStatePending, nil); err == nil {
		t.Fatal("ListTasks(pending) error = nil during redis outage")
	}
	if _, err := inspector.ListTasks(context.Background(), "q", taskqueue.TaskStateScheduled, nil); err == nil {
		t.Fatal("ListTasks(scheduled) error = nil during redis outage")
	}
	if n, err := inspector.BatchDeleteTasks(context.Background(), "q", taskqueue.TaskStatePending); err == nil || n != 0 {
		t.Fatalf("BatchDeleteTasks = (%d, %v) during redis outage", n, err)
	}
	mr.SetError("")
}
