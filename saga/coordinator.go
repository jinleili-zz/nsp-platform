// File: coordinator.go
// Package saga - Coordinator drives SAGA transaction state machine

package saga

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jinleili-zz/nsp-platform/logger"
)

// CoordinatorConfig holds configuration for the Coordinator.
type CoordinatorConfig struct {
	// WorkerCount is the number of concurrent transaction workers (default: 4).
	WorkerCount int
	// ScanInterval is the interval for scanning pending transactions (default: 5s).
	ScanInterval time.Duration
	// TimeoutScanInterval is the interval for scanning timed-out transactions (default: 30s).
	TimeoutScanInterval time.Duration
	// AsyncStepTimeout is the timeout for waiting on async step completion (default: 10 minutes).
	AsyncStepTimeout time.Duration
	// InstanceID is the unique identifier for this instance (for distributed locking).
	InstanceID string
	// LeaseDuration is the duration of the distributed lock lease (default: 5 minutes).
	LeaseDuration time.Duration
	// Logger is the optional module runtime logger. Defaults to logger.Platform().
	Logger logger.Logger
}

// DefaultCoordinatorConfig returns the default coordinator configuration.
func DefaultCoordinatorConfig() *CoordinatorConfig {
	return &CoordinatorConfig{
		WorkerCount:         4,
		ScanInterval:        5 * time.Second,
		TimeoutScanInterval: 30 * time.Second,
		AsyncStepTimeout:    10 * time.Minute,
		InstanceID:          "",
		LeaseDuration:       5 * time.Minute,
	}
}

// Coordinator drives SAGA transaction execution using a state machine.
type Coordinator struct {
	store    Store
	executor *Executor
	poller   *Poller
	config   *CoordinatorConfig

	taskQueue chan string // Queue of transaction IDs to process
	stopCh    chan struct{}
	wg        sync.WaitGroup

	// Track active transactions to prevent duplicate processing
	activeTxMu sync.Mutex
	activeTx   map[string]bool
	log        logger.Logger
}

// NewCoordinator creates a new Coordinator with the given dependencies.
// If cfg.InstanceID is empty, it generates one from hostname and PID.
func NewCoordinator(store Store, executor *Executor, poller *Poller, cfg *CoordinatorConfig) *Coordinator {
	if cfg == nil {
		cfg = DefaultCoordinatorConfig()
	}

	defaults := DefaultCoordinatorConfig()
	if cfg.WorkerCount <= 0 {
		cfg.WorkerCount = defaults.WorkerCount
	}
	if cfg.ScanInterval <= 0 {
		cfg.ScanInterval = defaults.ScanInterval
	}
	if cfg.TimeoutScanInterval <= 0 {
		cfg.TimeoutScanInterval = defaults.TimeoutScanInterval
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = defaults.LeaseDuration
	}
	if cfg.AsyncStepTimeout <= 0 {
		cfg.AsyncStepTimeout = defaults.AsyncStepTimeout
	}
	if cfg.InstanceID == "" {
		hostname, _ := os.Hostname()
		cfg.InstanceID = fmt.Sprintf("%s-%d", hostname, os.Getpid())
	}

	return &Coordinator{
		store:     store,
		executor:  executor,
		poller:    poller,
		config:    cfg,
		taskQueue: make(chan string, 1000),
		stopCh:    make(chan struct{}),
		activeTx:  make(map[string]bool),
		log:       resolveSagaLogger(cfg.Logger),
	}
}

// Start begins the coordinator's background tasks.
func (c *Coordinator) Start(ctx context.Context) {
	// Start worker goroutines
	for i := 0; i < c.config.WorkerCount; i++ {
		c.wg.Add(1)
		go c.worker(ctx, i)
	}

	// Start periodic recovery scan
	c.wg.Add(1)
	go c.recoveryScan(ctx)

	// Start timeout scanner
	c.wg.Add(1)
	go c.timeoutScanner(ctx)
}

// Stop gracefully stops the coordinator.
func (c *Coordinator) Stop() {
	close(c.stopCh)
	c.wg.Wait()
}

// Submit adds a transaction to the processing queue.
// If the transaction is already being processed, it will be skipped.
func (c *Coordinator) Submit(txID string) bool {
	c.activeTxMu.Lock()
	if c.activeTx[txID] {
		c.activeTxMu.Unlock()
		return false // Already processing
	}
	c.activeTx[txID] = true
	c.activeTxMu.Unlock()

	select {
	case c.taskQueue <- txID:
		return true
	default:
		// Queue is full, mark as inactive and log warning
		c.activeTxMu.Lock()
		delete(c.activeTx, txID)
		c.activeTxMu.Unlock()
		c.log.Warn("transaction queue is full, deferring to recovery",
			sagaFieldInstance, c.config.InstanceID,
			sagaFieldTxID, txID,
		)
		return false
	}
}

// worker processes transactions from the task queue.
func (c *Coordinator) worker(ctx context.Context, id int) {
	defer c.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case txID := <-c.taskQueue:
			c.driveTransaction(ctx, txID)
		}
	}
}

// Periodic discovery also covers a full local queue, a database outage at
// startup, and transactions whose previous owner crashed with a live lease.
func (c *Coordinator) recoveryScan(ctx context.Context) {
	defer c.wg.Done()
	ticker := time.NewTicker(c.config.ScanInterval)
	defer ticker.Stop()
	for {
		c.discover(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case <-ticker.C:
		}
	}
}

func (c *Coordinator) discover(ctx context.Context, expired bool) {
	capacity := min(100, cap(c.taskQueue)-len(c.taskQueue))
	if capacity == 0 {
		return
	}
	if store, ok := c.store.(recoveryStore); ok {
		ids, err := store.runnableIDs(ctx, capacity, expired)
		if err != nil {
			c.log.ErrorContext(ctx, "failed to discover transactions", sagaFieldInstance, c.config.InstanceID, logger.FieldError, err)
			return
		}
		for _, id := range ids {
			c.Submit(id)
		}
		return
	}
	// Older Store implementations reserve rows during discovery. Relinquish
	// those reservations before enqueueing; workers always perform a fresh claim.
	var txs []*Transaction
	var err error
	if expired {
		txs, err = c.store.ListTimedOutTransactions(ctx, c.config.InstanceID, c.config.LeaseDuration)
	} else {
		txs, err = c.store.ListRecoverableTransactions(ctx, c.config.InstanceID, capacity, c.config.LeaseDuration)
	}
	if err != nil {
		c.log.ErrorContext(ctx, "failed to list transactions", sagaFieldInstance, c.config.InstanceID, logger.FieldError, err)
		return
	}
	for _, tx := range txs {
		c.release(rehydrateSagaTraceContext(ctx, tx), tx.ID, c.config.InstanceID)
		if ctx.Err() == nil {
			c.Submit(tx.ID)
		}
	}
}

func (c *Coordinator) release(ctx context.Context, id, owner string) {
	cleanup, cancel := durableStoreContext(ctx)
	defer cancel()
	if err := c.store.ReleaseTransaction(cleanup, id, owner); err != nil {
		c.log.ErrorContext(cleanup, "failed to release transaction",
			sagaFieldInstance, c.config.InstanceID, sagaFieldTxID, id, logger.FieldError, err)
	}
}

// timeoutScanner periodically scans for timed-out transactions.
func (c *Coordinator) timeoutScanner(ctx context.Context) {
	defer c.wg.Done()

	ticker := time.NewTicker(c.config.TimeoutScanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.scanTimeouts(ctx)
		}
	}
}

// The worker checks deadlines after claiming. Already-compensating transactions
// retain their original cause even when recovery happens after the deadline.
func (c *Coordinator) scanTimeouts(ctx context.Context) { c.discover(ctx, true) }

func (c *Coordinator) keepLease(ctx context.Context, cancel context.CancelFunc, id, owner string, done chan<- error) {
	defer close(done)
	interval := max(time.Nanosecond, c.config.LeaseDuration/3)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	renew := c.store.ClaimTransaction
	if store, ok := c.store.(recoveryStore); ok {
		renew = store.renew
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			cancel()
			return
		case <-ticker.C:
			renewCtx, stop := context.WithTimeout(ctx, interval)
			ok, err := renew(renewCtx, id, owner, c.config.LeaseDuration)
			stop()
			if ctx.Err() != nil {
				return
			}
			if !ok || err != nil {
				cancel()
				if err == nil {
					err = errLeaseLost
				}
				done <- err
				return
			}
		}
	}
}

// driveTransaction drives a single transaction through its state machine.
// Uses distributed locking (ClaimTransaction/ReleaseTransaction) to ensure
// only one instance processes a given transaction at a time.
func (c *Coordinator) driveTransaction(ctx context.Context, txID string) {
	// Mark transaction as inactive when done
	defer func() {
		c.activeTxMu.Lock()
		delete(c.activeTx, txID)
		c.activeTxMu.Unlock()
	}()

	// Distributed claim: only one instance can drive this transaction
	owner := c.config.InstanceID
	if _, ok := c.store.(recoveryStore); ok {
		// A new generation per acquisition, including restarts with the same instance ID.
		owner = fmt.Sprintf("%.90s/%s", owner, uuid.NewString())
		ctx = context.WithValue(ctx, driveKey{}, driveLease{txID, owner})
	}
	claimed, err := c.store.ClaimTransaction(ctx, txID, owner, c.config.LeaseDuration)
	if err != nil {
		c.log.ErrorContext(ctx, "failed to claim transaction",
			sagaFieldInstance, c.config.InstanceID,
			sagaFieldTxID, txID,
			logger.FieldError, err,
		)
		return
	}
	if !claimed {
		// Another instance is processing this transaction
		return
	}
	// Start renewal before the first read. Report its result here so the
	// renewal goroutine never needs to share mutable trace state.
	ctx, cancel := context.WithCancel(ctx)
	txCtx := ctx
	done := make(chan error, 1)
	go c.keepLease(ctx, cancel, txID, owner, done)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			c.log.WarnContext(txCtx, "transaction lease renewal failed",
				sagaFieldInstance, c.config.InstanceID, sagaFieldTxID, txID, logger.FieldError, err)
		}
		c.release(txCtx, txID, owner)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		default:
		}

		// Get current transaction state
		tx, err := c.store.GetTransaction(ctx, txID)
		if err != nil {
			c.log.ErrorContext(ctx, "failed to load transaction",
				sagaFieldInstance, c.config.InstanceID,
				sagaFieldTxID, txID,
				logger.FieldError, err,
			)
			return
		}
		if tx == nil {
			c.log.WarnContext(ctx, "transaction not found during drive loop",
				sagaFieldInstance, c.config.InstanceID,
				sagaFieldTxID, txID,
			)
			return
		}
		txCtx = rehydrateSagaTraceContext(ctx, tx)

		// Get all steps
		steps, err := c.store.GetSteps(txCtx, txID)
		if err != nil {
			c.log.ErrorContext(txCtx, "failed to load transaction steps",
				appendTransactionLogFields([]any{
					sagaFieldInstance, c.config.InstanceID,
					logger.FieldError, err,
				}, tx)...,
			)
			return
		}

		if ctx.Err() != nil {
			return
		}
		// Drive based on current status
		switch tx.Status {
		case TxStatusPending:
			// Use CAS to prevent concurrent status change
			ok, err := c.store.UpdateTransactionStatusCAS(txCtx, txID, TxStatusPending, TxStatusRunning, "")
			if err != nil || !ok {
				// CAS failed, another instance already transitioned
				return
			}
			continue

		case TxStatusRunning:
			// Execute next step
			shouldContinue := c.executeNextStep(txCtx, tx, steps)
			if !shouldContinue {
				return
			}
			continue

		case TxStatusCompensating:
			// Execute compensation
			c.executeCompensation(txCtx, tx, steps)
			return

		case TxStatusSucceeded, TxStatusFailed:
			// Terminal state
			return
		}
	}
}

// executeNextStep finds and executes the next pending step.
// Returns true if the loop should continue, false if it should exit.
func (c *Coordinator) executeNextStep(ctx context.Context, tx *Transaction, steps []*Step) bool {
	if transactionTimedOut(tx) {
		return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
	}

	// A crash can separate committing a step from updating the progress
	// cursor. Repair it from the ordered, contiguous successful prefix.
	completed := 0
	for _, st := range steps {
		if st.Status != StepStatusSucceeded {
			break
		}
		completed = st.Index + 1
	}
	if completed > tx.CurrentStep {
		return c.advanceStep(ctx, tx, completed)
	}

	// Find the first step that needs execution
	var currentStep *Step
	allSucceeded := true

	for i := range steps {
		step := steps[i]
		switch step.Status {
		case StepStatusPending:
			if currentStep == nil {
				currentStep = step
			}
			allSucceeded = false
		case StepStatusRunning, StepStatusPolling:
			// A step is in progress, wait for it
			currentStep = step
			allSucceeded = false
		case StepStatusSucceeded:
			// Continue to next
		case StepStatusFailed:
			// Trigger compensation and continue loop to handle compensating status.
			// Reason carries step identity + cause so it can survive as the
			// transaction's final LastError (see executeCompensation).
			return c.triggerCompensation(ctx, tx, fmt.Sprintf("step[%d] %s failed: %s", step.Index, step.Name, step.LastError))
		default:
			allSucceeded = false
		}
	}

	// All steps succeeded - use CAS to prevent concurrent status overwrites
	if allSucceeded {
		if transactionTimedOut(tx) {
			return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
		}
		execCtx, cancel := withTransactionExecutionContext(ctx, tx)
		defer cancel()
		writeCtx, stop := context.WithTimeout(execCtx, sagaStoreWriteTimeout)
		defer stop()
		ok, err := c.store.UpdateTransactionStatusCAS(writeCtx, tx.ID, TxStatusRunning, TxStatusSucceeded, "")
		if !ok && ctx.Err() == nil && (transactionTimedOut(tx) || transactionExecutionTimedOut(execCtx)) {
			// A cancelled commit may have succeeded. Only running can switch
			// to compensating, then continue if that transition succeeded.
			return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
		}
		if err != nil {
			c.log.ErrorContext(ctx, "failed to mark transaction as succeeded",
				appendTransactionLogFields([]any{
					logger.FieldError, err,
				}, tx)...,
			)
		}
		if !ok {
			c.log.WarnContext(ctx, "transaction status already changed, skipping succeeded transition",
				appendTransactionLogFields(nil, tx)...,
			)
		}
		return false
	}

	// No step to execute
	if currentStep == nil {
		return false
	}

	// Handle step based on its current status
	switch currentStep.Status {
	case StepStatusPending, StepStatusRunning:
		if currentStep.Status == StepStatusRunning && currentStep.ActionResponse != nil {
			var task *PollTask
			if currentStep.Type == StepTypeAsync {
				task = newPollTask(tx, currentStep)
			}
			err := c.executor.persistAction(ctx, currentStep, currentStep.ActionResponse, task)
			if err != nil {
				c.log.ErrorContext(ctx, "failed to recover action result", stepErrorFields(tx.ID, currentStep, err)...)
			}
			return err == nil
		}
		// Running is an unresolved action. Reconcile it with the same idempotency
		// key. A committed async action is already polling and must not be sent again.
		return c.executeStep(ctx, tx, currentStep, steps)

	case StepStatusPolling:
		return c.waitForAsyncStep(ctx, tx, currentStep, steps)
	}

	return false
}

// executeStep executes a step based on its type.
func (c *Coordinator) executeStep(ctx context.Context, tx *Transaction, step *Step, steps []*Step) bool {
	switch step.Type {
	case StepTypeSync:
		return c.executeSyncStep(ctx, tx, step, steps)
	case StepTypeAsync:
		return c.executeAsyncStep(ctx, tx, step, steps)
	default:
		// Default to sync
		return c.executeSyncStep(ctx, tx, step, steps)
	}
}

// executeSyncStep executes a synchronous step.
func (c *Coordinator) executeSyncStep(ctx context.Context, tx *Transaction, step *Step, steps []*Step) bool {
	if transactionTimedOut(tx) {
		return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
	}

	execCtx, cancel := withTransactionExecutionContext(ctx, tx)
	defer cancel()

	err := c.executor.ExecuteStep(execCtx, tx, step, steps)
	if err == nil {
		if transactionTimedOut(tx) || transactionExecutionTimedOut(execCtx) {
			return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
		}

		return c.advanceStep(ctx, tx, step.Index+1)
	}

	if ctx.Err() != nil || errors.Is(err, errActionPersistence) || errors.Is(err, errStepStorage) {
		c.log.WarnContext(ctx, "deferring step to recovery", stepErrorFields(tx.ID, step, err)...)
		return false
	}
	if errors.Is(err, errTransactionExecutionTimeout) {
		return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
	}

	// Check error type
	if errors.Is(err, ErrStepRetryable) {
		// Retry the step
		return c.waitRetry(ctx, execCtx)
	}

	// Step failed, trigger compensation. Reason carries step identity + cause so
	// it can survive as the transaction's final LastError (see executeCompensation).
	cause := step.LastError
	if cause == "" {
		cause = err.Error()
	}
	reason := fmt.Sprintf("step[%d] %s failed: %s", step.Index, step.Name, cause)
	return c.triggerCompensation(ctx, tx, reason)
}

func (c *Coordinator) waitRetry(ctx, execCtx context.Context) bool {
	select {
	case <-c.stopCh:
		return false
	case <-execCtx.Done():
		return ctx.Err() == nil
	case <-time.After(time.Second):
		return true
	}
}

// executeAsyncStep initiates an asynchronous step.
func (c *Coordinator) executeAsyncStep(ctx context.Context, tx *Transaction, step *Step, steps []*Step) bool {
	if transactionTimedOut(tx) {
		return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
	}

	execCtx, cancel := withTransactionExecutionContext(ctx, tx)
	defer cancel()

	err := c.executor.ExecuteAsyncStep(execCtx, tx, step, steps)
	if err == nil {
		if transactionTimedOut(tx) || transactionExecutionTimedOut(execCtx) {
			return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
		}
		// Async step submitted, wait for poll result
		return c.waitForAsyncStep(ctx, tx, step, steps)
	}

	if ctx.Err() != nil || errors.Is(err, errActionPersistence) || errors.Is(err, errStepStorage) {
		c.log.WarnContext(ctx, "deferring step to recovery", stepErrorFields(tx.ID, step, err)...)
		return false
	}
	if errors.Is(err, errTransactionExecutionTimeout) {
		return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
	}

	// Check error type
	if errors.Is(err, ErrStepRetryable) {
		return c.waitRetry(ctx, execCtx)
	}

	// Step failed, trigger compensation. Reason carries step identity + cause so
	// it can survive as the transaction's final LastError (see executeCompensation).
	cause := step.LastError
	if cause == "" {
		cause = err.Error()
	}
	reason := fmt.Sprintf("step[%d] %s failed: %s", step.Index, step.Name, cause)
	return c.triggerCompensation(ctx, tx, reason)
}

// The step result is already durable. A failed progress write can be
// retried during recovery without repeating the action.
func (c *Coordinator) advanceStep(ctx context.Context, tx *Transaction, next int) bool {
	execCtx, cancel := withTransactionExecutionContext(ctx, tx)
	defer cancel()
	writeCtx, stop := context.WithTimeout(execCtx, sagaStoreWriteTimeout)
	defer stop()
	err := c.store.UpdateTransactionStep(writeCtx, tx.ID, next)
	if ctx.Err() != nil {
		return false
	}
	if transactionTimedOut(tx) || transactionExecutionTimedOut(execCtx) {
		return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
	}
	if err != nil {
		c.log.ErrorContext(ctx, "failed to advance transaction step", sagaFieldTxID, tx.ID, logger.FieldError, err)
		return false
	}
	return true
}

// Notifications are only wake-ups: the poller may live in another process,
// or the notification may have been sent for a previous step.
func (c *Coordinator) waitForAsyncStep(ctx context.Context, tx *Transaction, step *Step, _ []*Step) bool {
	txCtx, cancel := withTransactionExecutionContext(ctx, tx)
	defer cancel()
	notify := c.poller.RegisterNotify(tx.ID)
	defer c.poller.UnregisterNotify(tx.ID)
	deadline := time.Now().Add(c.config.AsyncStepTimeout)
	delay := time.Second
	for {
		if ctx.Err() != nil {
			return false
		}
		if transactionTimedOut(tx) || transactionExecutionTimedOut(txCtx) {
			return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
		}
		// A read that began before expiry cannot settle a step timeout.
		expired := !time.Now().Before(deadline)
		readCtx, stop := context.WithTimeout(txCtx, 2*time.Second)
		current, err := c.store.GetStep(readCtx, step.ID)
		stop()
		if ctx.Err() != nil {
			return false
		}
		if transactionTimedOut(tx) || transactionExecutionTimedOut(txCtx) {
			return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
		}
		switch {
		case err != nil:
			c.log.WarnContext(ctx, "failed to reload async step", stepErrorFields(tx.ID, step, err)...)
			delay = min(2*delay, 30*time.Second)
		case current == nil:
			return c.triggerCompensation(ctx, tx, fmt.Sprintf("async step %s not found", step.ID))
		case current.Status == StepStatusSucceeded:
			return c.advanceStep(ctx, tx, current.Index+1)
		case current.Status == StepStatusFailed:
			reason := fmt.Sprintf("step[%d] %s failed: %s", current.Index, current.Name, current.LastError)
			return c.triggerCompensation(ctx, tx, reason)
		case current.Status != StepStatusPolling:
			return true
		case expired:
			// Re-check under the same parent row lock as poll completion.
			if s, ok := c.store.(interface {
				timeoutPolling(context.Context, string, string) error
			}); ok {
				settleCtx, stop := context.WithTimeout(txCtx, sagaStoreWriteTimeout)
				err := s.timeoutPolling(settleCtx, tx.ID, step.ID)
				stop()
				if err != nil {
					if ctx.Err() == nil && transactionTimedOut(tx) {
						return c.triggerCompensation(ctx, tx, errTransactionExecutionTimeout.Error())
					}
					c.log.ErrorContext(ctx, "failed to settle step timeout", stepErrorFields(tx.ID, step, err)...)
					return false
				}
				return true
			}
			return c.triggerCompensation(ctx, tx, "timeout waiting for async step")
		default:
			delay = time.Second
		}
		wait := delay
		if !expired {
			wait = min(wait, time.Until(deadline))
		}
		select {
		case <-c.stopCh:
			return false
		case <-txCtx.Done():
		case <-notify:
		case <-time.After(wait):
		}
	}
}

// Continue driving only after a confirmed transition. If the write failed or
// its outcome is unknown, let recovery reload the durable state on a new claim.
func (c *Coordinator) triggerCompensation(ctx context.Context, tx *Transaction, reason string) bool {
	if ctx.Err() != nil {
		return false
	}
	writeCtx, cancel := durableStoreContext(ctx)
	defer cancel()

	ok, err := c.store.UpdateTransactionStatusCAS(writeCtx, tx.ID, TxStatusRunning, TxStatusCompensating, reason)
	if err != nil {
		c.log.ErrorContext(ctx, "failed to switch transaction to compensating",
			appendTransactionLogFields([]any{
				logger.FieldError, err,
				"reason", reason,
			}, tx)...,
		)
		return false
	}
	if !ok {
		c.log.WarnContext(ctx, "transaction status already changed, skipping compensation trigger",
			appendTransactionLogFields([]any{
				"reason", reason,
			}, tx)...,
		)
	}
	return ok
}

func needsCompensation(step *Step) bool {
	switch step.Status {
	case StepStatusSucceeded, StepStatusPolling, StepStatusCompensating:
		return true
	case StepStatusRunning:
		return step.ActionResponse != nil
	case StepStatusFailed:
		// The action was accepted, but exhausting the query budget tells
		// us nothing about its outcome. Explicit failure and failed undo
		// have different persisted reasons and must not be retried here.
		return step.Type == StepTypeAsync && step.ActionResponse != nil &&
			step.PollMaxTimes > 0 && step.LastError == pollTimeoutReason(step.PollMaxTimes)
	}
	return false
}

// executeCompensation executes compensation for all compensatable steps in reverse order.
func (c *Coordinator) executeCompensation(ctx context.Context, tx *Transaction, steps []*Step) {
	// Capture the trigger reason persisted by triggerCompensation: it is the root
	// cause and must remain the final LastError when all compensations succeed.
	reason := tx.LastError
	if latest, err := c.store.GetTransaction(ctx, tx.ID); err == nil && latest != nil {
		reason = latest.LastError
	}

	// Find all steps that need compensation. Async steps that already reached the
	// polling phase have submitted their forward action and must also be rolled
	// back on timeout-triggered compensation.
	var toCompensate []*Step
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if needsCompensation(step) {
			toCompensate = append(toCompensate, step)
		}
	}

	// Reconstruct compensation failures persisted before a crash first: a step whose
	// compensation failed is stored as failed with the compensation prefix and is
	// therefore excluded from toCompensate when compensation is re-driven by a
	// recovering instance. Scan in reverse execution order so the chronologically
	// first compensation failure wins, and seed firstCompErr before the loop so a
	// failure in this run cannot hide an earlier persisted one.
	allCompensated := true
	var firstCompErr error
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if st.Status == StepStatusFailed && strings.HasPrefix(st.LastError, compensationFailurePrefix) {
			firstCompErr = fmt.Errorf("step[%d] %s: %s", st.Index, st.Name, st.LastError)
			break
		}
	}

	// Execute compensation for each step
	for _, step := range toCompensate {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		default:
		}

		err := c.executor.CompensateStep(ctx, tx, step, steps)
		if err != nil {
			c.log.ErrorContext(ctx, "step compensation failed",
				appendStepLogFields(appendTransactionLogFields([]any{
					logger.FieldError, err,
				}, tx), step)...,
			)
			// Only a persisted business failure ends this attempt. A storage
			// failure or shutdown leaves the compensation recoverable.
			if ctx.Err() != nil || !errors.Is(err, ErrCompensationFailed) {
				return
			}
			allCompensated = false
			if firstCompErr == nil {
				firstCompErr = fmt.Errorf("step[%d] %s: %w", step.Index, step.Name, err)
			}
			// Continue to try other compensations
		}
	}

	// Mark skipped steps
	for _, step := range steps {
		if step.Status == StepStatusPending {
			if err := c.store.UpdateStepStatus(ctx, step.ID, StepStatusSkipped, ""); err != nil {
				c.log.ErrorContext(ctx, "failed to mark step as skipped",
					appendStepLogFields(appendTransactionLogFields([]any{
						logger.FieldError, err,
					}, tx), step)...,
				)
			}
		}
	}

	allCompensated = allCompensated && firstCompErr == nil

	// Update transaction status. Keep the root cause when compensation fully
	// succeeded; otherwise record the first compensation failure with a
	// machine-greppable prefix for alerting.
	if allCompensated {
		if err := c.store.UpdateTransactionStatus(ctx, tx.ID, TxStatusFailed, reason); err != nil {
			c.log.ErrorContext(ctx, "failed to mark transaction as failed after compensation",
				appendTransactionLogFields([]any{
					logger.FieldError, err,
				}, tx)...,
			)
		}
	} else {
		lastError := fmt.Sprintf("compensation partially failed: %v", firstCompErr)
		if err := c.store.UpdateTransactionStatus(ctx, tx.ID, TxStatusFailed, lastError); err != nil {
			c.log.ErrorContext(ctx, "failed to persist partially failed compensation state",
				appendTransactionLogFields([]any{
					logger.FieldError, err,
				}, tx)...,
			)
		}
	}
}
