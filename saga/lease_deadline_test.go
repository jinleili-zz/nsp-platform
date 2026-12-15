package saga

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLeaseExpiryDuringRowLockWait(t *testing.T) {
	for _, op := range []string{"write", "renew", "finish"} {
		t.Run(op, func(t *testing.T) {
			s, tx, step := runtimeFixture(t, StepStatusSucceeded)
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			ttl := 500 * time.Millisecond
			if op == "finish" {
				ttl = time.Minute
			}
			if won, err := s.ClaimTransaction(ctx, tx.ID, "holder", ttl); !won || err != nil {
				t.Fatalf("claim: %v %v", won, err)
			}
			execTestSQL(t, s.db, "UPDATE saga_transactions SET current_step=1,timeout_at=clock_timestamp()+interval '500 milliseconds'")
			current, err := s.GetTransaction(ctx, tx.ID)
			if err != nil {
				t.Fatal(err)
			}
			gate, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Rollback()
			if _, err = gate.ExecContext(ctx, "SELECT id FROM saga_transactions FOR UPDATE"); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			drive := context.WithValue(ctx, driveKey{}, driveLease{tx.ID, "holder"})
			go func() {
				switch op {
				case "write":
					result <- s.UpdateStepStatus(drive, step.ID, StepStatusFailed, "expired")
				case "renew":
					ok, err := s.renew(ctx, tx.ID, "holder", time.Minute)
					if err == nil && !ok {
						err = errLeaseLost
					}
					result <- err
				case "finish":
					c := NewCoordinator(s, nil, nil, nil)
					if !c.executeNextStep(drive, current, []*Step{step}) {
						result <- errors.New("expected to resume compensation")
						return
					}
					result <- nil
				}
			}()
			waitRuntime(t, "blocked on parent", func() bool {
				var blocked bool
				return gate.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))").Scan(&blocked) == nil && blocked
			})
			waitRuntime(t, "elapsed deadline", func() bool {
				var expired bool
				return gate.QueryRowContext(ctx, "SELECT timeout_at<=clock_timestamp() FROM saga_transactions").Scan(&expired) == nil && expired
			})
			if err := gate.Commit(); err != nil {
				t.Fatal(err)
			}
			err = <-result
			if op == "finish" {
				if err != nil {
					t.Fatal(err)
				}
				end, err := s.GetTransaction(ctx, tx.ID)
				if err != nil || end.Status != TxStatusCompensating || end.FinishedAt != nil || end.LastError != errTransactionExecutionTimeout.Error() {
					t.Fatalf("late CAS: %+v %v", end, err)
				}
			} else if !errors.Is(err, errLeaseLost) {
				t.Fatalf("expired %s: %v", op, err)
			}
			saved, err := s.GetStep(ctx, step.ID)
			if err != nil || saved.Status != StepStatusSucceeded {
				t.Fatalf("step=%+v err=%v", saved, err)
			}
		})
	}
}

func TestDeadlineCancelsInFlightSuccess(t *testing.T) {
	s, tx, _ := runtimeFixture(t, StepStatusSucceeded)
	execTestSQL(t, s.db, `UPDATE saga_transactions SET current_step=1, timeout_at=clock_timestamp()+interval '500 milliseconds';
 CREATE FUNCTION slow_success() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(1); RETURN NEW; END $$;
 CREATE TRIGGER slow_success BEFORE UPDATE OF status ON saga_transactions FOR EACH ROW WHEN (NEW.status='succeeded') EXECUTE FUNCTION slow_success()`)
	undo := 0
	e := newExecutorWithResponder(s, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/undo" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		undo++
		return newJSONResponse(200, `{"code":0}`), nil
	})
	NewCoordinator(s, e, nil, nil).driveTransaction(t.Context(), tx.ID)
	end, err := s.GetTransaction(t.Context(), tx.ID)
	if err != nil || end.Status != TxStatusFailed || undo != 1 || end.LastError != errTransactionExecutionTimeout.Error() {
		t.Fatalf("undo=%d tx=%+v err=%v", undo, end, err)
	}
}

func TestPollOwnerFitsColumn(t *testing.T) {
	s, _, step := runtimeFixture(t, StepStatusPolling)
	prefix := strings.Repeat("长", 64)
	seen := map[string]bool{}
	for _, name := range []string{prefix, prefix + "a", prefix + "b"} {
		tasks, err := s.AcquirePollTasks(t.Context(), name, 1)
		if err != nil || len(tasks) != 1 {
			t.Fatalf("claim %q: %v", name, err)
		}
		owner := tasks[0].LockedBy
		if len([]rune(owner)) != 64 || seen[owner] || (name == prefix && owner != prefix) {
			t.Fatalf("owner=%q", owner)
		}
		seen[owner] = true
		if err := s.ReleasePollTask(context.WithValue(t.Context(), pollKey{}, tasks[0]), step.ID); err != nil {
			t.Fatal(err)
		}
	}
}
