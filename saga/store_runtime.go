package saga

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

// The public Store is also implemented by applications. Keep the stronger
// runtime operations optional and keep all HTTP calls outside SQL transactions.
type actionStore interface {
	recordActionResult(context.Context, string, map[string]any) error
	completeAction(context.Context, *Step, map[string]any, *PollTask) error
}
type pollStore interface {
	completePoll(context.Context, *PollTask, StepStatus, string, map[string]any, int) error
}
type recoveryStore interface {
	runnableIDs(context.Context, int, bool) ([]string, error)
	renew(context.Context, string, string, time.Duration) (bool, error)
}

type driveLease struct{ id, owner string }
type driveKey struct{}
type pollKey struct{}

var errLeaseLost = errors.New("saga lease expired or superseded")

// Discovery never reserves work in a local queue. Only a worker may claim it.
func (s *PostgresStore) runnableIDs(ctx context.Context, limit int, expiredOnly bool) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM saga_transactions
 WHERE status IN ('pending','running','compensating')
 AND (locked_by IS NULL OR locked_until <= NOW())
 AND (NOT $1 OR timeout_at <= NOW())
 ORDER BY updated_at,id LIMIT $2`, expiredOnly, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PostgresStore) renew(ctx context.Context, id, owner string, d time.Duration) (bool, error) {
	r, err := s.db.ExecContext(ctx, `WITH held AS (
 SELECT id, locked_by, locked_until FROM saga_transactions WHERE id=$1 FOR UPDATE
 )
 UPDATE saga_transactions t SET locked_until=clock_timestamp()+$3*interval '1 microsecond'
 FROM held WHERE t.id=held.id AND held.locked_by=$2 AND held.locked_until>clock_timestamp()`, id, owner, d.Microseconds())
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

func oneRow(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errLeaseLost
	}
	return nil
}

// Lock the transaction row first, so a takeover and a write to a child
// step cannot pass each other between the ownership check and the write.
func (s *PostgresStore) withDrive(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if l, ok := ctx.Value(driveKey{}).(driveLease); ok {
		var valid bool
		// A locking SELECT can evaluate its projection before waiting. Read
		// the clock only after the locking CTE has returned the row.
		err = tx.QueryRowContext(ctx, `WITH held AS (
 SELECT locked_by, locked_until FROM saga_transactions WHERE id=$1 FOR UPDATE
 )
 SELECT COALESCE(locked_by=$2 AND locked_until>clock_timestamp(),false) FROM held`, l.id, l.owner).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return errLeaseLost
		}
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) driveExec(ctx context.Context, query string, args ...any) (r sql.Result, err error) {
	if ctx.Value(driveKey{}) == nil {
		return s.db.ExecContext(ctx, query, args...)
	}
	err = s.withDrive(ctx, func(tx *sql.Tx) error {
		var e error
		r, e = tx.ExecContext(ctx, query, args...)
		return e
	})
	return
}

// Responses are always objects. JSONB rejects valid JSON containing U+0000
// or numbers outside PostgreSQL's numeric range. In those cases only, retry
// the local transaction with the serialized object as a JSON string. The
// root #>> '{}' projection returns the object text for either representation.
func writeResponse(response map[string]any, save func(any) error) error {
	if response == nil {
		return save(nil)
	}
	body, err := json.Marshal(response)
	if err != nil {
		return err
	}
	err = save(body)
	var pg *pq.Error
	if !errors.As(err, &pg) || (pg.Code != "22P05" && pg.Code != "22003") {
		return err
	}
	quoted, err := json.Marshal(string(body))
	if err != nil {
		return err
	}
	return save(quoted)
}

func (s *PostgresStore) recordActionResult(ctx context.Context, id string, response map[string]any) error {
	return writeResponse(response, func(body any) error {
		return oneRow(s.driveExec(ctx, `UPDATE saga_steps SET action_response=$2 WHERE id=$1 AND status='running'`, id, body))
	})
}

func (s *PostgresStore) completeAction(ctx context.Context, step *Step, response map[string]any, task *PollTask) error {
	return writeResponse(response, func(body any) error {
		return s.withDrive(ctx, func(tx *sql.Tx) error {
			status := StepStatusSucceeded
			var next *time.Time
			if task != nil {
				status = StepStatusPolling
				next = &task.NextPollAt
			}
			if err := oneRow(tx.ExecContext(ctx, `UPDATE saga_steps SET action_response=$2,status=$3,
 last_error='',next_poll_at=$4,finished_at=CASE WHEN $3::varchar='succeeded' THEN NOW() END
 WHERE id=$1 AND status='running'`, step.ID, body, status, next)); err != nil {
				return err
			}
			if task == nil {
				return nil
			}
			return oneRow(tx.ExecContext(ctx, `INSERT INTO saga_poll_tasks(step_id,transaction_id,next_poll_at)
 VALUES($1,$2,$3) ON CONFLICT(step_id) DO UPDATE SET next_poll_at=$3,locked_by=NULL,locked_until=NULL`, step.ID, task.TransactionID, next))
		})
	})
}

// A poll claim never renews. The row ID, owner and database-issued expiry
// identify this acquisition even if an instance ID is reused after restart.
const pollClaim = " AND id=$2 AND locked_by=$3 AND locked_until=$4 AND locked_until>clock_timestamp()"

func (s *PostgresStore) pollExec(ctx context.Context, query, stepID string) error {
	if task, ok := ctx.Value(pollKey{}).(*PollTask); ok {
		return oneRow(s.db.ExecContext(ctx, query+pollClaim, stepID, task.ID, task.LockedBy, task.LockedUntil))
	}
	_, err := s.db.ExecContext(ctx, query, stepID)
	return err
}

// Coordinator timeouts and poll completion serialize on the parent row.
func lockPolling(ctx context.Context, tx *sql.Tx, task *PollTask) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM saga_transactions WHERE id=$1 AND status='running' FOR UPDATE`, task.TransactionID).Scan(&id)
	if err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, `SELECT step_id FROM saga_poll_tasks WHERE step_id=$1`+pollClaim+" FOR UPDATE",
		task.StepID, task.ID, task.LockedBy, task.LockedUntil).Scan(&id)
}

func (s *PostgresStore) completePoll(ctx context.Context, task *PollTask, status StepStatus, reason string, response map[string]any, count int) error {
	return writeResponse(response, func(body any) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = lockPolling(ctx, tx, task); err != nil {
			return err
		}
		if err = oneRow(tx.ExecContext(ctx, `UPDATE saga_steps SET action_response=COALESCE($2::jsonb,action_response),
 status=$3,last_error=$4,finished_at=NOW(),poll_count=$5,next_poll_at=NULL
 WHERE id=$1 AND status='polling' AND transaction_id=$6`, task.StepID, body, status, reason, count, task.TransactionID)); err != nil {
			return err
		}
		if err = oneRow(tx.ExecContext(ctx, `DELETE FROM saga_poll_tasks WHERE step_id=$1`+pollClaim,
			task.StepID, task.ID, task.LockedBy, task.LockedUntil)); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *PostgresStore) timeoutPolling(ctx context.Context, id, stepID string) error {
	return s.withDrive(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE saga_transactions SET status='compensating',
 last_error='timeout waiting for async step',updated_at=NOW()
 WHERE id=$1 AND status='running' AND EXISTS
 (SELECT 1 FROM saga_steps WHERE id=$2 AND transaction_id=$1 AND status='polling')`, id, stepID)
		return err
	})
}
