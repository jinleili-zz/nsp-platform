package saga

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func execTestSQL(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func runtimeFixture(t *testing.T, status StepStatus) (*PostgresStore, *Transaction, *Step) {
	t.Helper()
	s := NewPostgresStore(setupTestDB(t))
	tx := &Transaction{ID: "tx", Status: TxStatusRunning, CreatedAt: time.Now(), UpdatedAt: time.Now(), Payload: map[string]any{"id": int64(9007199254740993)}}
	step := &Step{ID: "step", TransactionID: tx.ID, Type: StepTypeAsync, Status: status, ActionMethod: "POST", ActionURL: "/create", CompensateMethod: "POST", CompensateURL: "/undo", PollURL: "/state", PollMaxTimes: 3, PollSuccessPath: "$.status", PollSuccessValue: "done"}
	ctx := context.Background()
	if err := s.CreateTransactionWithSteps(ctx, tx, []*Step{step}); err != nil {
		t.Fatal(err)
	}
	if status == StepStatusPolling {
		if err := s.CreatePollTask(ctx, newPollTask(tx, step)); err != nil {
			t.Fatal(err)
		}
	}
	return s, tx, step
}

func claimOne(t *testing.T, s *PostgresStore) *PollTask {
	t.Helper()
	tasks, err := s.AcquirePollTasks(context.Background(), "same-owner", 1)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("acquired %d: %v", len(tasks), err)
	}
	return tasks[0]
}

func TestPollFinalizationAtomicity(t *testing.T) {
	for name, event := range map[string]string{
		"response": "TRIGGER reject_write BEFORE UPDATE OF action_response ON saga_steps",
		"status":   "TRIGGER reject_write BEFORE UPDATE OF status ON saga_steps",
		"delete":   "TRIGGER reject_write BEFORE DELETE ON saga_poll_tasks",
		"commit":   "CONSTRAINT TRIGGER reject_write AFTER DELETE ON saga_poll_tasks DEFERRABLE INITIALLY DEFERRED",
	} {
		t.Run(name, func(t *testing.T) {
			s, tx, step := runtimeFixture(t, StepStatusPolling)
			ctx := context.Background()
			execTestSQL(t, s.db, `CREATE FUNCTION reject_write() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'injected failure'; END $$;
 CREATE `+event+` FOR EACH ROW EXECUTE FUNCTION reject_write()`)
			p := NewPoller(s, newExecutorWithResponder(s, func(*http.Request) (*http.Response, error) {
				return newJSONResponse(200, `{"code":0,"status":"done","id":9007199254740993,"decimal":1.25,"str":"007"}`), nil
			}), nil)
			ch := p.RegisterNotify(tx.ID)
			p.processPollTask(ctx, claimOne(t, s))
			got, err := s.GetStep(ctx, step.ID)
			if err != nil || got.Status != StepStatusPolling || got.ActionResponse != nil || got.PollCount != 0 || got.FinishedAt != nil || len(ch) != 0 {
				t.Fatalf("partial commit %+v notify=%d err=%v", got, len(ch), err)
			}
			execTestSQL(t, s.db, "DROP FUNCTION reject_write() CASCADE")
			p.processPollTask(ctx, claimOne(t, s))
			got, err = s.GetStep(ctx, step.ID)
			if err != nil || got.Status != StepStatusSucceeded || got.PollCount != 1 || got.FinishedAt == nil || len(ch) != 1 {
				t.Fatalf("retry %+v: %v", got, err)
			}
			var count int
			if err = s.db.QueryRow("SELECT COUNT(*) FROM saga_poll_tasks").Scan(&count); err != nil || count != 0 {
				t.Fatalf("tasks %d: %v", count, err)
			}
			durable, err := s.GetTransaction(ctx, tx.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, data := range []map[string]any{durable.Payload, got.ActionResponse} {
				url, err := RenderURL("/resource/{action_response.id}", map[string]any{"action_response": data})
				if err != nil || url != "/resource/9007199254740993" {
					t.Fatalf("URL=%s: %v", url, err)
				}
			}
			for key, want := range map[string]string{"decimal": "1.25", "str": "007", "id": "9007199254740993", "code": "0"} {
				if v, err := ExtractByPath(got.ActionResponse, "$."+key); err != nil || v != want {
					t.Fatalf("%s=%s: %v", key, v, err)
				}
			}
		})
	}
}

func TestOldPollerCannotMutateNewClaim(t *testing.T) {
	s, _, step := runtimeFixture(t, StepStatusPolling)
	old := claimOne(t, s)
	ctx := context.WithValue(context.Background(), pollKey{}, old)
	execTestSQL(t, s.db, "UPDATE saga_poll_tasks SET locked_until=NOW()-interval '1 second'")
	current := claimOne(t, s)
	for _, err := range []error{
		s.ReleasePollTask(ctx, step.ID), s.DeletePollTask(ctx, step.ID),
		s.IncrementStepPollCount(ctx, step.ID, time.Now().Add(time.Hour)),
		s.completePoll(ctx, old, StepStatusFailed, "stale", nil, 1),
	} {
		if err == nil {
			t.Fatal("stale poller changed new claim")
		}
	}
	got, err := s.GetStep(ctx, step.ID)
	if err != nil || got.PollCount != 0 || got.Status != StepStatusPolling {
		t.Fatalf("unexpected step %+v: %v", got, err)
	}
	if err := s.completePoll(context.Background(), current, StepStatusSucceeded, "", map[string]any{"code": 0}, 1); err != nil {
		t.Fatal(err)
	}
}

func TestPollAttemptBudget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		max        int
		done, fail bool
		want       StepStatus
	}{
		{"one", 1, false, false, StepStatusFailed}, {"pending", 3, false, false, StepStatusFailed},
		{"last succeeds", 3, true, false, StepStatusSucceeded}, {"HTTP errors", 2, false, true, StepStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, step := runtimeFixture(t, StepStatusPolling)
			execTestSQL(t, s.db, "UPDATE saga_steps SET poll_max_times=$1", tc.max)
			n := 0
			p := NewPoller(s, newExecutorWithResponder(s, func(*http.Request) (*http.Response, error) {
				n++
				if tc.fail {
					return nil, errors.New("poll unavailable")
				}
				if tc.done && n == tc.max {
					return newJSONResponse(200, `{"code":0,"status":"done"}`), nil
				}
				return newJSONResponse(200, `{"code":0,"status":"processing"}`), nil
			}), nil)
			ctx := context.Background()
			for range tc.max {
				p.processPollTask(ctx, claimOne(t, s))
			}
			got, err := s.GetStep(ctx, step.ID)
			if err != nil || n != tc.max || got.PollCount != n || got.Status != tc.want {
				t.Fatalf("calls=%d step=%+v err=%v", n, got, err)
			}
		})
	}
}

func TestActionStorageFailureRecovery(t *testing.T) {
	for _, kind := range []StepType{StepTypeAsync, StepTypeSync} {
		t.Run(string(kind), func(t *testing.T) {
			s, tx, step := runtimeFixture(t, StepStatusPending)
			ctx := context.Background()
			if kind == StepTypeSync {
				execTestSQL(t, s.db, "UPDATE saga_steps SET step_type='sync'; ALTER TABLE saga_steps ADD CONSTRAINT reject_action CHECK(status<>'succeeded')")
			} else {
				execTestSQL(t, s.db, "ALTER TABLE saga_poll_tasks ADD CONSTRAINT reject_action CHECK(false)")
			}
			calls := 0
			e := newExecutorWithResponder(s, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/create" || r.Header.Get("X-Idempotency-Key") != step.ID {
					t.Errorf("unexpected request %v", r)
				}
				calls++
				return newJSONResponse(200, `{"code":0,"id":"created"}`), nil
			})
			c := NewCoordinator(s, e, NewPoller(s, e, nil), nil)
			c.driveTransaction(ctx, tx.ID)
			got, err := s.GetStep(ctx, step.ID)
			if err != nil || got.Status != StepStatusRunning || got.ActionResponse["id"] != "created" {
				t.Fatalf("missing recoverable result %+v: %v", got, err)
			}
			if kind == StepTypeSync {
				execTestSQL(t, s.db, "ALTER TABLE saga_steps DROP CONSTRAINT reject_action")
			} else {
				execTestSQL(t, s.db, "ALTER TABLE saga_poll_tasks DROP CONSTRAINT reject_action")
			}
			restarted := NewCoordinator(s, e, NewPoller(s, e, nil), nil)
			if !restarted.executeNextStep(ctx, tx, []*Step{got}) {
				t.Fatal("failed to recover")
			}
			want := StepStatusSucceeded
			if kind == StepTypeAsync {
				want = StepStatusPolling
				claimOne(t, s)
			}
			got, err = s.GetStep(ctx, step.ID)
			if err != nil || got.Status != want || calls != 1 {
				t.Fatalf("calls=%d step=%+v err=%v", calls, got, err)
			}
		})
	}
}

func TestSubmitOnceDefinitionID(t *testing.T) {
	e := newTestEngine(t, "replay")
	defer e.db.Close()
	ctx := context.Background()
	def := &SagaDefinition{Steps: []Step{{Type: StepTypeSync}}}
	id, err := e.SubmitOnce(ctx, "key", def)
	if err != nil || id == "" || id != def.ID {
		t.Fatalf("first %q: %v", id, err)
	}
	def.ID = ""
	replay, err := e.SubmitOnce(ctx, "key", def)
	if err != nil || id != replay || def.ID != id {
		t.Fatalf("replay %q def.ID %q: %v", replay, def.ID, err)
	}
	def.Name = "changed"
	if _, err = e.SubmitOnce(ctx, "key", def); !errors.Is(err, ErrSagaDefinitionConflict) || def.ID != id {
		t.Fatalf("conflict %+v: %v", def, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = e.Submit(cancelled, def); err == nil || def.ID != id {
		t.Fatalf("failure %+v: %v", def, err)
	}
}

func TestIsolatedConnections(t *testing.T) {
	for i := range 2 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			s, _, _ := runtimeFixture(t, StepStatusPending)
			conn, err := s.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var count int
			if err = s.db.QueryRow("SELECT COUNT(*) FROM saga_transactions WHERE id='tx'").Scan(&count); err != nil || count != 1 {
				t.Fatalf("second connection: %d %v", count, err)
			}
		})
	}
}

func waitRuntime(t *testing.T, desc string, check func() bool) {
	t.Helper()
	limit := time.Now().Add(6 * time.Second)
	for time.Now().Before(limit) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", desc)
}

func TestStopDuringAsyncWaitAndImmediateRestart(t *testing.T) {
	s, tx, _ := runtimeFixture(t, StepStatusPolling)
	ctx := context.Background()
	first := newTestEngine(t, "restart")
	first.poller.config.ScanInterval = time.Hour
	if err := first.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitRuntime(t, "registered wait", func() bool {
		first.poller.notifyMu.RLock()
		defer first.poller.notifyMu.RUnlock()
		return first.poller.notifyChan[tx.ID] != nil
	})
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := s.db.QueryRow("SELECT locked_by IS NULL AND locked_until IS NULL AND status='running' FROM saga_transactions").Scan(&ok); err != nil || !ok {
		t.Fatalf("stop did not release running transaction: %v", err)
	}
	if err := s.completePoll(ctx, claimOne(t, s), StepStatusSucceeded, "", map[string]any{"code": 0}, 1); err != nil {
		t.Fatal(err)
	}
	next := newTestEngine(t, "restart")
	if err := next.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer next.Stop()
	status, err := waitForStatus(ctx, next, tx.ID, 3*time.Second, "succeeded")
	if err != nil {
		t.Fatal(err)
	}
	if status.CurrentStep != 1 {
		t.Fatalf("recovered progress = %d, want 1", status.CurrentStep)
	}
}

func TestHeartbeatAndStaleCoordinatorWrites(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusPolling)
	c := NewCoordinator(s, nil, NewPoller(s, nil, nil), &CoordinatorConfig{InstanceID: "A", LeaseDuration: 300 * time.Millisecond})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); c.driveTransaction(ctx, tx.ID) }()
	var owner string
	var initial time.Time
	waitRuntime(t, "owner", func() bool {
		return s.db.QueryRow("SELECT locked_by,locked_until FROM saga_transactions").Scan(&owner, &initial) == nil
	})
	waitRuntime(t, "renewed lease", func() bool {
		var until time.Time
		return s.db.QueryRow("SELECT locked_until FROM saga_transactions WHERE locked_by=$1", owner).Scan(&until) == nil && until.After(initial.Add(300*time.Millisecond))
	})
	if won, err := s.ClaimTransaction(ctx, tx.ID, "B", time.Minute); err != nil || won {
		t.Fatalf("heartbeat lost: %v %v", won, err)
	}
	execTestSQL(t, s.db, "UPDATE saga_transactions SET locked_until=NOW()-interval '1 second'")
	if won, err := s.ClaimTransaction(ctx, tx.ID, "B", time.Minute); err != nil || !won {
		t.Fatalf("takeover: %v %v", won, err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("old coordinator continued after failed renewal")
	}
	stale := context.WithValue(ctx, driveKey{}, driveLease{tx.ID, owner})
	if err := s.UpdateTransactionStep(stale, tx.ID, 1); !errors.Is(err, errLeaseLost) {
		t.Fatalf("progress: %v", err)
	}
	if err := s.UpdateStepStatus(stale, step.ID, StepStatusFailed, "old"); !errors.Is(err, errLeaseLost) {
		t.Fatalf("step: %v", err)
	}
	if ok, err := s.UpdateTransactionStatusCAS(stale, tx.ID, TxStatusRunning, TxStatusCompensating, "old"); ok || !errors.Is(err, errLeaseLost) {
		t.Fatalf("old CAS %v %v", ok, err)
	}
	var held bool
	if err := s.db.QueryRow("SELECT locked_by='B' AND status='running' AND current_step=0 FROM saga_transactions").Scan(&held); err != nil || !held {
		t.Fatalf("new ownership lost: %v", err)
	}
}

type firstScanFails struct {
	*PostgresStore
	failed bool
}

func (s *firstScanFails) runnableIDs(ctx context.Context, limit int, expiredOnly bool) ([]string, error) {
	if !expiredOnly && !s.failed {
		s.failed = true
		return nil, errors.New("transient scan failure")
	}
	return s.PostgresStore.runnableIDs(ctx, limit, expiredOnly)
}

func TestPeriodicRecoveryAfterQueueOverflowAndScanFailure(t *testing.T) {
	db := setupTestDB(t)
	s := &firstScanFails{PostgresStore: NewPostgresStore(db)}
	execTestSQL(t, db, `INSERT INTO saga_transactions(id,status) SELECT 'backlog-'||i,'pending' FROM generate_series(1,105) i;
 INSERT INTO saga_transactions(id,status,locked_by,locked_until) VALUES ('crash','running','dead',NOW()+interval '350 milliseconds');
 INSERT INTO saga_transactions(id,status,last_error,timeout_at) VALUES ('undo','compensating','original cause',NOW()-interval '1 second')`)
	c := NewCoordinator(s, nil, nil, &CoordinatorConfig{WorkerCount: 4, ScanInterval: 30 * time.Millisecond, TimeoutScanInterval: 40 * time.Millisecond})
	e := &Engine{store: s, coordinator: c}
	ctx := t.Context()
	for len(c.taskQueue) < cap(c.taskQueue) {
		c.taskQueue <- "occupied"
	}
	id, err := e.Submit(ctx, &SagaDefinition{})
	if err != nil || id == "" || c.activeTx[id] {
		t.Fatalf("queue setup: %s %v", id, err)
	}
	for len(c.taskQueue) > 0 {
		<-c.taskQueue
	}
	c.Start(ctx)
	defer c.Stop()
	waitRuntime(t, "all batches and expired owner", func() bool {
		var n int
		return db.QueryRow("SELECT COUNT(*) FROM saga_transactions WHERE status='succeeded'").Scan(&n) == nil && n == 107
	})
	undo, err := s.GetTransaction(ctx, "undo")
	if err != nil || undo.Status != TxStatusFailed || undo.LastError != "original cause" {
		t.Fatalf("compensation: %+v %v", undo, err)
	}
}

func TestRecoveredConfirmedActionCompensatesAfterDeadline(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusRunning)
	execTestSQL(t, s.db, `UPDATE saga_steps SET action_response='{"code":0,"id":9007199254740993}',compensate_url='/undo/{action_response.id}';
 UPDATE saga_transactions SET timeout_at=NOW()-interval '1 second'`)
	calls := 0
	e := newExecutorWithResponder(s, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/undo/9007199254740993" {
			t.Errorf("wrong compensation path: %s", req.URL.Path)
		}
		calls++
		return newJSONResponse(200, `{"code":0}`), nil
	})
	c := NewCoordinator(s, e, NewPoller(s, e, nil), nil)
	c.driveTransaction(t.Context(), tx.ID)
	got, err := s.GetStep(t.Context(), step.ID)
	if err != nil || got.Status != StepStatusCompensated || calls != 1 {
		t.Fatalf("step=%+v calls=%d err=%v", got, calls, err)
	}
}

func TestCompensationStorageFailureRemainsRecoverable(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusSucceeded)
	execTestSQL(t, s.db, `UPDATE saga_transactions SET status='compensating', last_error='root cause';
	ALTER TABLE saga_steps ADD CONSTRAINT reject_compensation CHECK(status<>'compensated')`)
	calls := 0
	e := newExecutorWithResponder(s, func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Idempotency-Key") != step.ID+"-compensate" {
			t.Error("unexpected compensation key")
		}
		calls++
		return newJSONResponse(200, `{"code":0}`), nil
	})
	c := NewCoordinator(s, e, nil, nil)
	c.driveTransaction(t.Context(), tx.ID)
	got, err := s.GetTransaction(t.Context(), tx.ID)
	if err != nil || got.Status != TxStatusCompensating || calls != 1 {
		t.Fatalf("tx=%+v calls=%d err=%v", got, calls, err)
	}
	execTestSQL(t, s.db, "ALTER TABLE saga_steps DROP CONSTRAINT reject_compensation")
	c.driveTransaction(t.Context(), tx.ID)
	got, err = s.GetTransaction(t.Context(), tx.ID)
	if err != nil || got.Status != TxStatusFailed || got.LastError != "root cause" || calls != 2 {
		t.Fatalf("tx=%+v calls=%d err=%v", got, calls, err)
	}
}

func TestObsoletePollTaskCleanup(t *testing.T) {
	for _, status := range []TxStatus{TxStatusFailed, TxStatusSucceeded, TxStatusCompensating} {
		t.Run(string(status), func(t *testing.T) {
			s, _, _ := runtimeFixture(t, StepStatusPolling)
			task := claimOne(t, s)
			execTestSQL(t, s.db, "UPDATE saga_transactions SET status=$1", status)
			NewPoller(s, nil, nil).processPollTask(t.Context(), task)
			var total, claimed int
			if err := s.db.QueryRow("SELECT count(*),count(locked_by) FROM saga_poll_tasks").Scan(&total, &claimed); err != nil {
				t.Fatal(err)
			}
			want := 0
			if status == TxStatusCompensating {
				want = 1
			}
			if total != want || claimed != 0 {
				t.Fatalf("status=%s remaining=%d claimed=%d", status, total, claimed)
			}
		})
	}
}

// Block the first writer at saga_steps, after it has locked the parent.
// The second writer must wait on that parent and observe the first commit.
func TestPollCompletionRacesStepTimeout(t *testing.T) {
	for _, first := range []string{"poll", "timeout"} {
		t.Run(first, func(t *testing.T) {
			s, tx, step := runtimeFixture(t, StepStatusPolling)
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			task := claimOne(t, s)
			if ok, err := s.ClaimTransaction(ctx, tx.ID, "coordinator", time.Minute); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			drive := context.WithValue(ctx, driveKey{}, driveLease{tx.ID, "coordinator"})
			gate, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Rollback()
			if _, err = gate.ExecContext(ctx, "LOCK TABLE saga_steps IN ACCESS EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
			polled, settled := make(chan error, 1), make(chan error, 1)
			poll := func() { polled <- s.completePoll(ctx, task, StepStatusSucceeded, "", map[string]any{"id": "late"}, 1) }
			timeout := func() { settled <- s.timeoutPolling(drive, tx.ID, step.ID) }
			a, b := poll, timeout
			if first == "timeout" {
				a, b = b, a
			}
			go a()
			var pid int
			waitRuntime(t, "first writer blocked on steps", func() bool {
				return gate.QueryRowContext(ctx, "SELECT pid FROM pg_locks WHERE relation='saga_steps'::regclass AND NOT granted").Scan(&pid) == nil
			})
			go b()
			waitRuntime(t, "second writer blocked on parent", func() bool {
				var waiting bool
				err := gate.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)
				return err == nil && waiting
			})
			if err := gate.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-settled; err != nil {
				t.Fatal(err)
			}
			pollErr := <-polled
			now, err := s.GetTransaction(ctx, tx.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.GetStep(ctx, step.ID)
			if err != nil {
				t.Fatal(err)
			}
			if first == "poll" {
				if pollErr != nil || now.Status != TxStatusRunning || got.Status != StepStatusSucceeded || got.PollCount != 1 || got.ActionResponse["id"] != "late" {
					t.Fatalf("poll first: %v, tx=%+v step=%+v", pollErr, now, got)
				}
			} else if !errors.Is(pollErr, sql.ErrNoRows) || now.Status != TxStatusCompensating || got.Status != StepStatusPolling || got.ActionResponse != nil || got.PollCount != 0 {
				t.Fatalf("timeout first: %v, tx=%+v step=%+v", pollErr, now, got)
			}
		})
	}
}

func TestRecoveryAfterLastPoll(t *testing.T) {
	for _, tc := range []struct {
		name            string
		explicitFailure bool
		want            StepStatus
		wantUndo        int
	}{
		{"connection lost", false, StepStatusCompensated, 1},
		{"explicit rejection", true, StepStatusFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, tx, step := runtimeFixture(t, StepStatusPending)
			execTestSQL(t, s.db, `UPDATE saga_steps SET poll_max_times=1, poll_failure_path='$.status', poll_failure_value='failed'`)
			ctx := t.Context()
			calls, undo := 0, 0
			e := newExecutorWithResponder(s, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/create":
					calls++
					return newJSONResponse(200, `{"code":0,"id":"accepted"}`), nil
				case "/state":
					if tc.explicitFailure {
						return newJSONResponse(200, `{"code":0,"status":"failed"}`), nil
					}
					return nil, errors.New("connection lost")
				case "/undo":
					undo++
					if key := r.Header.Get("X-Idempotency-Key"); key != step.ID+"-compensate" {
						t.Errorf("compensation key %q", key)
					}
					return newJSONResponse(200, `{"code":0}`), nil
				}
				return nil, fmt.Errorf("unexpected URL %v", r.URL)
			})
			current, err := s.GetStep(ctx, step.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.ExecuteAsyncStep(ctx, tx, current, []*Step{current}); err != nil {
				t.Fatal(err)
			}
			NewPoller(s, e, nil).processPollTask(ctx, claimOne(t, s))
			// Simulate a restart between persisting the poll and handling its notification.
			for range 2 {
				NewCoordinator(s, e, NewPoller(s, e, nil), nil).driveTransaction(ctx, tx.ID)
			}
			end, err := s.GetTransaction(ctx, tx.ID)
			if err != nil || end.Status != TxStatusFailed || end.LastError == "" {
				t.Fatalf("transaction %+v: %v", end, err)
			}
			got, err := s.GetStep(ctx, step.ID)
			if err != nil || got.Status != tc.want || calls != 1 || undo != tc.wantUndo || got.PollCount != 1 {
				t.Fatalf("create=%d undo=%d step=%+v err=%v", calls, undo, got, err)
			}
		})
	}
}
