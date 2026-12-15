// File: coordinator_async_step_notify_test.go
// Package saga - Tests for async steps finished by another instance

package saga

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const (
	finishedElsewhereTxID   = "tx-async-finished-elsewhere"
	finishedElsewhereStepID = "step-async-finished-elsewhere"
)

// newStepReadCoordinator returns a coordinator for one polling step whose
// poller is never started, so only the step row or the timeout can end its
// wait. Every read of the step goes through readStep.
func newStepReadCoordinator(readStep func(ctx context.Context, current *Step) (*Step, error), asyncStepTimeout time.Duration) (*Coordinator, *regressionStore) {
	store := newRegressionStore()
	tx := &Transaction{ID: finishedElsewhereTxID, Status: TxStatusRunning}
	step := &Step{
		ID:            finishedElsewhereStepID,
		TransactionID: tx.ID,
		Index:         0,
		Name:          "poll-step",
		Type:          StepTypeAsync,
		Status:        StepStatusPolling,
	}
	store.put(tx, step)
	store.getStepHook = func(ctx context.Context, stepID string, current *Step) (*Step, error) {
		return readStep(ctx, current)
	}

	poller := NewPoller(store, nil, &PollerConfig{})
	coordinator := NewCoordinator(store, nil, poller, &CoordinatorConfig{AsyncStepTimeout: asyncStepTimeout})
	return coordinator, store
}

// newWaitingCoordinator returns a coordinator whose step looks still polling
// on the first read and finished afterwards, as if another instance ran the
// finishing poll: poll notifications stay inside one process, so that
// instance cannot notify this coordinator.
func newWaitingCoordinator(finished StepStatus, lastError string, asyncStepTimeout time.Duration) (*Coordinator, *regressionStore) {
	reads := 0
	return newStepReadCoordinator(func(ctx context.Context, current *Step) (*Step, error) {
		reads++
		if reads == 1 {
			return current, nil
		}
		finishedStep := cloneStep(current)
		finishedStep.Status = finished
		finishedStep.LastError = lastError
		return finishedStep, nil
	}, asyncStepTimeout)
}

func waitForFinishedElsewhereStep(t *testing.T, coordinator *Coordinator) {
	t.Helper()

	tx := &Transaction{ID: finishedElsewhereTxID, Status: TxStatusRunning}
	step := &Step{ID: finishedElsewhereStepID, Index: 0, Status: StepStatusPolling}
	if !coordinator.waitForAsyncStep(context.Background(), tx, step, []*Step{step}) {
		t.Fatal("expected waitForAsyncStep to keep driving after the step was finished elsewhere")
	}
}

func TestCoordinatorWaitForAsyncStepTrustsStepRowOnTimeout(t *testing.T) {
	// The wait is shorter than any periodic re-read, so the timeout itself is
	// what has to notice the finished step.
	coordinator, store := newWaitingCoordinator(StepStatusSucceeded, "", 200*time.Millisecond)

	waitForFinishedElsewhereStep(t, coordinator)

	updatedTx, _ := store.GetTransaction(context.Background(), finishedElsewhereTxID)
	if updatedTx.Status != TxStatusRunning || updatedTx.CurrentStep != 1 {
		t.Fatalf("expected the transaction to advance past the finished step without compensation, got status %q current step %d",
			updatedTx.Status, updatedTx.CurrentStep)
	}
}

func TestCoordinatorWaitForAsyncStepRereadsStepRowWhileWaiting(t *testing.T) {
	const asyncStepTimeout = 5 * time.Second
	coordinator, store := newWaitingCoordinator(StepStatusSucceeded, "", asyncStepTimeout)

	start := time.Now()
	waitForFinishedElsewhereStep(t, coordinator)
	if elapsed := time.Since(start); elapsed >= asyncStepTimeout {
		t.Fatalf("expected the finished step to be noticed before the %v timeout, took %v", asyncStepTimeout, elapsed)
	}

	updatedTx, _ := store.GetTransaction(context.Background(), finishedElsewhereTxID)
	if updatedTx.Status != TxStatusRunning || updatedTx.CurrentStep != 1 {
		t.Fatalf("expected the transaction to advance past the finished step without compensation, got status %q current step %d",
			updatedTx.Status, updatedTx.CurrentStep)
	}
}

func TestCoordinatorWaitForAsyncStepKeepsCauseWhenFailedElsewhere(t *testing.T) {
	coordinator, store := newWaitingCoordinator(StepStatusFailed, "poll returned failure value", 5*time.Second)

	waitForFinishedElsewhereStep(t, coordinator)

	updatedTx, _ := store.GetTransaction(context.Background(), finishedElsewhereTxID)
	if updatedTx.Status != TxStatusCompensating {
		t.Fatalf("expected the transaction to switch to %q when the step failed elsewhere, got %q",
			TxStatusCompensating, updatedTx.Status)
	}
	if want := "step[0] poll-step failed: poll returned failure value"; updatedTx.LastError != want {
		t.Fatalf("expected the step failure as the compensation reason, got %q", updatedTx.LastError)
	}
}

func TestCoordinatorWaitForAsyncStepRetriesStepRowReadOnTimeout(t *testing.T) {
	// The step times out before any periodic re-read. The read that should
	// settle the timeout fails once, then shows the step finished elsewhere.
	// A failed read must not be taken as proof that the step is still polling.
	reads := 0
	coordinator, store := newStepReadCoordinator(func(ctx context.Context, current *Step) (*Step, error) {
		reads++
		switch reads {
		case 1:
			return current, nil
		case 2:
			return nil, errors.New("transient database error")
		}
		finishedStep := cloneStep(current)
		finishedStep.Status = StepStatusSucceeded
		return finishedStep, nil
	}, 100*time.Millisecond)

	waitForFinishedElsewhereStep(t, coordinator)

	updatedTx, _ := store.GetTransaction(context.Background(), finishedElsewhereTxID)
	if updatedTx.Status != TxStatusRunning || updatedTx.CurrentStep != 1 {
		t.Fatalf("expected the transaction to advance past the finished step without compensation, got status %q current step %d",
			updatedTx.Status, updatedTx.CurrentStep)
	}
}

func TestCoordinatorWaitForAsyncStepBacksOffWhenStepRowReadFails(t *testing.T) {
	// The periodic read fails once and then shows the step finished elsewhere.
	start := time.Now()
	var readDelays []time.Duration
	coordinator, store := newStepReadCoordinator(func(ctx context.Context, current *Step) (*Step, error) {
		readDelays = append(readDelays, time.Since(start))
		if len(readDelays) == 1 {
			return current, nil
		}
		if len(readDelays) == 2 {
			return nil, errors.New("database unavailable")
		}
		finishedStep := cloneStep(current)
		finishedStep.Status = StepStatusSucceeded
		return finishedStep, nil
	}, 10*time.Second)

	waitForFinishedElsewhereStep(t, coordinator)

	// Without backoff the retry would follow the failed read by the base interval.
	if len(readDelays) != 3 {
		t.Fatalf("expected three step reads, got %d", len(readDelays))
	}
	if gap := readDelays[2] - readDelays[1]; gap < 2*time.Second-200*time.Millisecond {
		t.Fatalf("expected a failed step read to double the check interval, got a %v gap", gap)
	}
	updatedTx, _ := store.GetTransaction(context.Background(), finishedElsewhereTxID)
	if updatedTx.Status != TxStatusRunning || updatedTx.CurrentStep != 1 {
		t.Fatalf("expected the transaction to advance past the finished step without compensation, got status %q current step %d",
			updatedTx.Status, updatedTx.CurrentStep)
	}
}

func TestCoordinatorWaitForAsyncStepStopDoesNotCompensate(t *testing.T) {
	store := newRegressionStore()
	tx := &Transaction{ID: "tx-async-stop", Status: TxStatusRunning}
	step := &Step{
		ID:            "step-async-stop",
		TransactionID: tx.ID,
		Index:         0,
		Name:          "poll-step",
		Type:          StepTypeAsync,
		Status:        StepStatusPolling,
	}
	store.put(tx, step)

	poller := NewPoller(store, nil, &PollerConfig{})
	coordinator := NewCoordinator(store, nil, poller, &CoordinatorConfig{AsyncStepTimeout: time.Minute})

	// Engine.Stop cancels its context first and closes the stop channel right after.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		done <- coordinator.waitForAsyncStep(ctx, tx,
			&Step{ID: step.ID, Index: 0, Status: StepStatusPolling}, []*Step{step})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	coordinator.Stop()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected waitForAsyncStep to return after the engine stopped")
	}

	updatedTx, _ := store.GetTransaction(context.Background(), tx.ID)
	if updatedTx.Status != TxStatusRunning {
		t.Fatalf("expected a stopped engine to leave the transaction untouched, got status %q with last error %q",
			updatedTx.Status, updatedTx.LastError)
	}
}

func TestAsyncStepFinishedByAnotherInstanceAdvancesTransaction(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	store := NewPostgresStore(db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var polls, compensations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			polls.Add(1)
			writeSuccessEnvelope(t, w, map[string]any{"status": "success"})
		case "/compensate":
			compensations.Add(1)
			writeSuccessEnvelope(t, w, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	executor := NewExecutor(store, &ExecutorConfig{HTTPTimeout: 2 * time.Second}, nil)

	const asyncStepTimeout = 5 * time.Second
	// Instance A drives the transaction. Its own poller never scans.
	pollerA := NewPoller(store, executor, &PollerConfig{ScanInterval: time.Hour, InstanceID: "instance-a"})
	coordinatorA := NewCoordinator(store, executor, pollerA, &CoordinatorConfig{
		WorkerCount:         1,
		TimeoutScanInterval: time.Minute,
		AsyncStepTimeout:    asyncStepTimeout,
		InstanceID:          "instance-a",
		LeaseDuration:       time.Minute,
	})
	// Instance B only polls, so the finishing poll is always run by B.
	pollerB := NewPoller(store, executor, &PollerConfig{
		ScanInterval: 50 * time.Millisecond,
		BatchSize:    10,
		InstanceID:   "instance-b",
	})

	now := time.Now()
	tx := &Transaction{
		ID:        "tx-finished-elsewhere",
		Status:    TxStatusRunning,
		Payload:   map[string]any{},
		CreatedAt: now,
		UpdatedAt: now,
	}
	step := &Step{
		ID:               "step-finished-elsewhere",
		TransactionID:    tx.ID,
		Index:            0,
		Name:             "async-step",
		Type:             StepTypeAsync,
		Status:           StepStatusPolling,
		ActionMethod:     http.MethodPost,
		ActionURL:        server.URL + "/action",
		CompensateMethod: http.MethodPost,
		CompensateURL:    server.URL + "/compensate",
		PollURL:          server.URL + "/status",
		PollMethod:       http.MethodGet,
		PollIntervalSec:  1,
		PollMaxTimes:     10,
		PollSuccessPath:  "$.status",
		PollSuccessValue: "success",
		PollFailurePath:  "$.status",
		PollFailureValue: "failed",
		MaxRetry:         1,
	}
	if err := store.CreateTransactionWithSteps(ctx, tx, []*Step{step}); err != nil {
		t.Fatalf("CreateTransactionWithSteps() error = %v", err)
	}
	if err := store.CreatePollTask(ctx, &PollTask{
		StepID:        step.ID,
		TransactionID: tx.ID,
		NextPollAt:    time.Now(),
	}); err != nil {
		t.Fatalf("CreatePollTask() error = %v", err)
	}

	pollerB.Start(ctx)
	defer pollerB.Stop()
	coordinatorA.Start(ctx)
	defer coordinatorA.Stop()
	coordinatorA.Submit(tx.ID)

	start := time.Now()
	deadline := start.Add(asyncStepTimeout + 2*time.Second)
	var final *Transaction
	for time.Now().Before(deadline) {
		got, err := store.GetTransaction(ctx, tx.ID)
		if err != nil {
			t.Fatalf("GetTransaction() error = %v", err)
		}
		if got != nil && (got.Status == TxStatusSucceeded || got.Status == TxStatusFailed) {
			final = got
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final == nil {
		t.Fatal("expected the transaction to reach a terminal state")
	}
	if final.Status != TxStatusSucceeded {
		t.Fatalf("expected the transaction to succeed, got %q with last error %q", final.Status, final.LastError)
	}
	if compensations.Load() != 0 {
		t.Fatalf("expected no compensation for a step that succeeded, got %d calls", compensations.Load())
	}
	if elapsed := time.Since(start); elapsed >= asyncStepTimeout {
		t.Fatalf("expected the transaction to succeed before the %v step timeout, took %v", asyncStepTimeout, elapsed)
	}
}

func TestAsyncDeadlineDuringReadOrBackoff(t *testing.T) {
	for _, block := range []bool{false, true} {
		name := "failed reads"
		if block {
			name = "blocked read"
		}
		t.Run(name, func(t *testing.T) {
			reads := 0
			c, s := newStepReadCoordinator(func(ctx context.Context, st *Step) (*Step, error) {
				reads++
				if reads == 1 {
					return st, nil
				}
				if block {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, errors.New("unavailable")
			}, 30*time.Millisecond)
			ctx, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			tx, _ := s.GetTransaction(ctx, finishedElsewhereTxID)
			steps, _ := s.GetSteps(ctx, tx.ID)
			deadline := time.Now().Add(200 * time.Millisecond)
			tx.TimeoutAt = &deadline
			c.waitForAsyncStep(ctx, tx, steps[0], steps)
			got, _ := s.GetTransaction(ctx, tx.ID)
			if reads < 2 || ctx.Err() != nil || got.Status != TxStatusCompensating || got.LastError != "transaction timeout" {
				t.Fatalf("reads=%d status=%s error=%q ctx=%v", reads, got.Status, got.LastError, ctx.Err())
			}
		})
	}
}

func TestPreviousStepNotificationOnlyWakesCurrentStep(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s := newRegressionStore()
	tx := &Transaction{ID: "late", Status: TxStatusRunning, CurrentStep: 1}
	step := &Step{ID: "second", Index: 1, TransactionID: tx.ID, Type: StepTypeAsync, Status: StepStatusPolling}
	s.put(tx, step)
	p := NewPoller(s, nil, nil)
	c := NewCoordinator(s, nil, p, nil)
	reads := 0
	s.getStepHook = func(_ context.Context, id string, current *Step) (*Step, error) {
		reads++
		if reads == 1 {
			p.notify(tx.ID, PollResultSuccess)
		} else {
			cancel()
		}
		return current, nil
	}
	if c.waitForAsyncStep(ctx, tx, step, nil) {
		t.Fatal("late success advanced step")
	}
	got, _ := s.GetTransaction(ctx, tx.ID)
	if reads != 2 || got.CurrentStep != 1 || got.Status != TxStatusRunning {
		t.Fatalf("unexpected state %+v reads=%d", got, reads)
	}
}

type blockedProgressStore struct{ *regressionStore }

func (s *blockedProgressStore) UpdateTransactionStep(ctx context.Context, id string, next int) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestTransactionDeadlineInterruptsProgressWrite(t *testing.T) {
	store := &blockedProgressStore{newRegressionStore()}
	deadline := time.Now().Add(100 * time.Millisecond)
	tx := &Transaction{ID: "progress", Status: TxStatusRunning, TimeoutAt: &deadline}
	step := &Step{ID: "completed", TransactionID: tx.ID, Status: StepStatusSucceeded}
	store.put(tx, step)
	c := NewCoordinator(store, nil, NewPoller(store, nil, nil), nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if !c.waitForAsyncStep(ctx, tx, step, nil) || ctx.Err() != nil {
		t.Fatal("progress write outlived transaction deadline")
	}
	got, err := store.GetTransaction(ctx, tx.ID)
	if err != nil || got.Status != TxStatusCompensating || got.LastError != errTransactionExecutionTimeout.Error() {
		t.Fatalf("transaction=%+v err=%v", got, err)
	}
}
