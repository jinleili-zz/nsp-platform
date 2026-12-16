// File: poller.go
// Package saga - Polling worker for async SAGA steps

package saga

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jinleili-zz/nsp-platform/logger"
)

// PollerConfig holds configuration for the Poller.
type PollerConfig struct {
	// ScanInterval is the interval between poll task scans (default: 3s).
	ScanInterval time.Duration
	// BatchSize is the maximum number of poll tasks to process per scan (default: 20).
	BatchSize int
	// InstanceID is the unique identifier for this instance (for distributed locking).
	InstanceID string
	// Logger is the optional module runtime logger. Defaults to logger.Platform().
	Logger logger.Logger
}

// DefaultPollerConfig returns the default poller configuration.
func DefaultPollerConfig() *PollerConfig {
	return &PollerConfig{
		ScanInterval: 3 * time.Second,
		BatchSize:    20,
		InstanceID:   "",
	}
}

// PollResult indicates the result of a poll operation.
type PollResult int

const (
	// PollResultPending indicates the async operation is still in progress.
	PollResultPending PollResult = iota
	// PollResultSuccess indicates the async operation succeeded.
	PollResultSuccess
	// PollResultFailure indicates the async operation failed.
	PollResultFailure
	// PollResultTimeout indicates the poll attempts exceeded the maximum.
	PollResultTimeout
	// PollResultError indicates an error occurred during polling.
	PollResultError
)

// Poller handles polling for async step completion.
type Poller struct {
	store      Store
	executor   *Executor
	config     *PollerConfig
	notifyMu   sync.RWMutex
	notifyChan map[string]chan PollResult
	stopCh     chan struct{}
	wg         sync.WaitGroup
	log        logger.Logger
}

// NewPoller creates a new Poller with the given store, executor, and configuration.
func NewPoller(store Store, executor *Executor, cfg *PollerConfig) *Poller {
	if cfg == nil {
		cfg = DefaultPollerConfig()
	}

	return &Poller{
		store:      store,
		executor:   executor,
		config:     cfg,
		notifyChan: make(map[string]chan PollResult),
		stopCh:     make(chan struct{}),
		log:        resolveSagaLogger(cfg.Logger),
	}
}

// Start begins the polling loop in a background goroutine.
func (p *Poller) Start(ctx context.Context) {
	p.wg.Add(1)
	go p.pollLoop(ctx)
}

// Stop gracefully stops the poller and waits for all goroutines to finish.
func (p *Poller) Stop() {
	close(p.stopCh)
	p.wg.Wait()
}

// RegisterNotify creates or returns an existing notification channel for a transaction.
// The Coordinator should call this before starting an async step.
func (p *Poller) RegisterNotify(txID string) chan PollResult {
	p.notifyMu.Lock()
	defer p.notifyMu.Unlock()

	// Return existing channel if any (avoid overwriting)
	if ch, exists := p.notifyChan[txID]; exists {
		return ch
	}

	ch := make(chan PollResult, 1)
	p.notifyChan[txID] = ch
	return ch
}

// UnregisterNotify removes the notification channel for a transaction.
// The channel is not closed because poller goroutines may still hold a
// reference and attempt a best-effort send after deregistration.
func (p *Poller) UnregisterNotify(txID string) {
	p.notifyMu.Lock()
	defer p.notifyMu.Unlock()

	if _, exists := p.notifyChan[txID]; exists {
		delete(p.notifyChan, txID)
	}
}

// notify sends a poll result to the registered channel for a transaction.
func (p *Poller) notify(txID string, result PollResult) {
	p.notifyMu.RLock()
	ch, exists := p.notifyChan[txID]
	p.notifyMu.RUnlock()

	if exists {
		select {
		case ch <- result:
		default:
			// Channel is full or closed, skip
		}
	}
}

// pollLoop is the main polling loop.
func (p *Poller) pollLoop(ctx context.Context) {
	defer p.wg.Done()

	ticker := time.NewTicker(p.config.ScanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.scanAndProcess(ctx)
		}
	}
}

// scanAndProcess acquires and processes poll tasks.
func (p *Poller) scanAndProcess(ctx context.Context) {
	// Acquire poll tasks
	tasks, err := p.store.AcquirePollTasks(ctx, p.config.InstanceID, p.config.BatchSize)
	if err != nil {
		p.log.ErrorContext(ctx, "failed to acquire poll tasks",
			sagaFieldInstance, p.config.InstanceID,
			logger.FieldError, err,
		)
		return
	}

	// Process each task in a separate goroutine
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func(t *PollTask) {
			defer wg.Done()
			p.processPollTask(ctx, t)
		}(task)
	}
	wg.Wait()
}

// processPollTask processes a single poll task.
func (p *Poller) processPollTask(ctx context.Context, task *PollTask) {
	ctx = context.WithValue(ctx, pollKey{}, task)
	taskFields := []any{
		sagaFieldInstance, p.config.InstanceID,
		sagaFieldTxID, task.TransactionID,
		sagaFieldStepID, task.StepID,
	}

	// Get step information
	step, err := p.store.GetStep(ctx, task.StepID)
	if err != nil {
		p.log.ErrorContext(ctx, "failed to load poll step",
			append(taskFields, logger.FieldError, err)...,
		)
		p.releasePollTask(ctx, task)
		return
	}
	if step == nil || step.Status != StepStatusPolling {
		p.deleteObsolete(ctx, task, step)
		return
	}

	// Get transaction information
	tx, err := p.store.GetTransaction(ctx, task.TransactionID)
	if err != nil {
		p.log.ErrorContext(ctx, "failed to load poll transaction",
			append(taskFields, logger.FieldError, err)...,
		)
		p.releasePollTask(ctx, task)
		return
	}
	// A previous owner may have left a polling row behind. Terminal
	// transactions cannot resume polling. Read errors above are transient.
	txCtx := rehydrateSagaTraceContext(ctx, tx)
	if tx == nil || tx.Status == TxStatusSucceeded || tx.Status == TxStatusFailed {
		p.deleteObsolete(txCtx, task, step)
		return
	}
	if tx.Status != TxStatusRunning {
		p.releasePollTask(txCtx, task)
		return
	}

	// Get all steps for template rendering
	allSteps, err := p.store.GetSteps(txCtx, task.TransactionID)
	if err != nil {
		p.log.ErrorContext(txCtx, "failed to load steps for poll transaction",
			appendStepLogFields(appendTransactionLogFields([]any{
				sagaFieldInstance, p.config.InstanceID,
				logger.FieldError, err,
			}, tx), step)...,
		)
		p.releasePollTask(txCtx, task)
		return
	}

	// A row from an older release may already have exhausted its budget.
	if step.PollMaxTimes > 0 && step.PollCount >= step.PollMaxTimes {
		p.finishPoll(txCtx, task, step, PollResultTimeout, nil, "")
		return
	}
	response, err := p.executor.Poll(txCtx, tx, step, allSteps)
	if txCtx.Err() != nil {
		p.releasePollTask(txCtx, task)
		return
	}
	step.PollCount++
	if err == nil {
		var success, failure bool
		success, failure, err = MatchPollResult(response, step)
		if success {
			p.finishPoll(txCtx, task, step, PollResultSuccess, response, "")
			return
		}
		if failure {
			p.finishPoll(txCtx, task, step, PollResultFailure, nil, "poll returned failure value")
			return
		}
	}
	if err != nil {
		p.log.ErrorContext(txCtx, "poll request failed",
			appendStepLogFields(appendTransactionLogFields([]any{sagaFieldInstance, p.config.InstanceID, logger.FieldError, err}, tx), step)...)
		if IsSigningError(err) {
			p.finishPoll(txCtx, task, step, PollResultFailure, nil, err.Error())
			return
		}
	}
	if step.PollMaxTimes > 0 && step.PollCount >= step.PollMaxTimes {
		p.finishPoll(txCtx, task, step, PollResultTimeout, nil, "")
		return
	}
	p.scheduleNextPoll(txCtx, task, step)
}

// This reason also identifies an inconclusive poll on recovery. Keep the
// persisted format compatible with earlier releases.
func pollTimeoutReason(limit int) string {
	return fmt.Sprintf("poll timeout: exceeded %d attempts", limit)
}

// Notify only after the durable result is visible. On an uncertain commit,
// release the original claim if it still exists. The next pass checks status
// before making any additional HTTP calls.
func (p *Poller) finishPoll(ctx context.Context, task *PollTask, step *Step, result PollResult, response map[string]any, reason string) {
	status := StepStatusFailed
	if result == PollResultSuccess {
		status = StepStatusSucceeded
	}
	if result == PollResultTimeout {
		reason = pollTimeoutReason(step.PollMaxTimes)
	}
	writeCtx, cancel := durableStoreContext(ctx)
	defer cancel()
	var err error
	if s, ok := p.store.(pollStore); ok {
		err = s.completePoll(writeCtx, task, status, reason, response, step.PollCount)
	} else {
		if response != nil {
			err = p.store.UpdateStepResponse(writeCtx, step.ID, response)
		}
		if err == nil {
			err = p.store.UpdateStepStatus(writeCtx, step.ID, status, reason)
		}
		if err == nil {
			err = p.store.DeletePollTask(writeCtx, step.ID)
		}
	}
	if err != nil {
		p.log.ErrorContext(ctx, "failed to commit poll result", stepErrorFields(task.TransactionID, step, err)...)
		p.releasePollTask(ctx, task)
		return
	}
	p.notify(task.TransactionID, result)
}

// scheduleNextPoll schedules the next poll attempt.
func (p *Poller) scheduleNextPoll(ctx context.Context, task *PollTask, step *Step) {
	// Calculate next poll time
	nextPollAt := time.Now().Add(time.Duration(step.PollIntervalSec) * time.Second)

	// Increment poll count and update next poll time
	if err := p.store.IncrementStepPollCount(ctx, step.ID, nextPollAt); err != nil {
		p.log.ErrorContext(ctx, "failed to reschedule next poll", stepErrorFields(task.TransactionID, step, err)...)
	}

	// Release the poll task (unlock it)
	p.releasePollTask(ctx, task)
}

func (p *Poller) deleteObsolete(ctx context.Context, task *PollTask, step *Step) {
	if err := p.store.DeletePollTask(ctx, task.StepID); err != nil {
		if step == nil {
			step = &Step{ID: task.StepID}
		}
		p.log.WarnContext(ctx, "failed to delete obsolete poll task", stepErrorFields(task.TransactionID, step, err)...)
	}
}

// releasePollTask releases the lock on a poll task.
func (p *Poller) releasePollTask(ctx context.Context, task *PollTask) {
	cleanup, cancel := durableStoreContext(ctx)
	defer cancel()
	if err := p.store.ReleasePollTask(cleanup, task.StepID); err != nil {
		p.log.ErrorContext(ctx, "failed to release poll task",
			sagaFieldTxID, task.TransactionID, sagaFieldStepID, task.StepID,
			sagaFieldInstance, p.config.InstanceID,
			logger.FieldError, err,
		)
	}
}
