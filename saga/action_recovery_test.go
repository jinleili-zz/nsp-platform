package saga

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

type lostActionResult struct {
	*regressionStore
	writes int
}

func (s *lostActionResult) UpdateStepResponse(ctx context.Context, id string, body map[string]any) error {
	s.writes++
	if s.writes <= 3 {
		return errors.New("unavailable")
	}
	return s.regressionStore.UpdateStepResponse(ctx, id, body)
}

func TestRecoveryReusesKeyWhenAllLocalResultWritesFail(t *testing.T) {
	for _, kind := range []StepType{StepTypeSync, StepTypeAsync} {
		t.Run(string(kind), func(t *testing.T) {
			s := &lostActionResult{regressionStore: newRegressionStore()}
			tx := &Transaction{ID: "tx", Status: TxStatusRunning}
			step := &Step{ID: "action", Type: kind, Status: StepStatusPending, TransactionID: tx.ID, ActionURL: "/create", PollURL: "/poll", PollSuccessPath: "$.status", PollSuccessValue: "done"}
			s.put(tx, step)
			created := map[string]bool{}
			requests := 0
			e := newExecutorWithResponder(s, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/poll" {
					return newJSONResponse(200, `{"code":0,"status":"done"}`), nil
				}
				key := r.Header.Get("X-Idempotency-Key")
				if r.URL.Path != "/create" || key != step.ID {
					t.Errorf("unexpected %s, key %q", r.URL.Path, key)
				}
				created[key] = true
				requests++
				return newJSONResponse(200, `{"code":0,"id":"resource"}`), nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			NewCoordinator(s, e, NewPoller(s, e, nil), nil).driveTransaction(ctx, tx.ID)
			saved, _ := s.GetStep(ctx, step.ID)
			if saved.Status != StepStatusRunning || requests != 1 {
				t.Fatalf("step=%+v requests=%d", saved, requests)
			}
			poller := NewPoller(s, e, nil)
			c := NewCoordinator(s, e, poller, nil)
			if kind == StepTypeAsync {
				s.getStepHook = func(ctx context.Context, id string, st *Step) (*Step, error) {
					s.getStepHook = nil
					poller.processPollTask(ctx, &PollTask{StepID: id, TransactionID: tx.ID})
					return st, nil
				}
			}
			c.driveTransaction(ctx, tx.ID)
			result, _ := s.GetTransaction(ctx, tx.ID)
			if result.Status != TxStatusSucceeded || len(created) != 1 || requests != 2 {
				t.Fatalf("result=%+v creations=%v requests=%d", result, created, requests)
			}
		})
	}
}

func TestEnvelopeRejectsTrailingValuesAndPreservesIDs(t *testing.T) {
	if _, err := parseHTTPResponseEnvelope(newJSONResponse(200, `{"code":0} {}`)); err == nil {
		t.Fatal("accepted trailing JSON")
	}
	m, err := parseHTTPResponseEnvelope(newJSONResponse(200, `{"code":0.0,"id":9007199254740993,"small":12,"fraction":1.230,"str":"007"}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := RenderURL("/{action_response.id}/{action_response.small}/{action_response.fraction}/{action_response.str}", map[string]any{"action_response": m})
	if err != nil || got != "/9007199254740993/12/1.23/007" {
		t.Fatalf("rendered %q: %v", got, err)
	}
}

func TestExactExponentMatching(t *testing.T) {
	for raw, want := range map[string]string{
		"1e0": "1", "0.001e2": "0.1", "-2.5E+1": "-25", "1.23e-2": "0.0123", "-0.0e1": "0", "9.007199254740993e15": "9007199254740993", "1e900000000": "1e900000000",
	} {
		m, err := parseHTTPResponseEnvelope(newJSONResponse(200, `{"code":0,"value":`+raw+`}`))
		if err != nil {
			t.Fatal(err)
		}
		if value, err := ExtractByPath(m, "$.value"); err != nil || value != want {
			t.Errorf("%s became %q, want %q: %v", raw, value, want, err)
		}
	}
}

func TestShutdownOnFinalCompensationRequest(t *testing.T) {
	store := newRegressionStore()
	tx := &Transaction{ID: "shutdown", Status: TxStatusCompensating, LastError: "original failure"}
	step := &Step{ID: "retry", TransactionID: tx.ID, Status: StepStatusSucceeded, CompensateMethod: http.MethodPost, CompensateURL: "/undo", MaxRetry: 1}
	store.put(tx, step)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	e := newExecutorWithResponder(store, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("X-Idempotency-Key") != "retry-compensate" {
			t.Error("changed compensation key")
		}
		switch calls {
		case 1:
			return nil, errors.New("transient")
		case 2:
			cancel()
			return nil, context.Canceled
		default:
			return newJSONResponse(200, `{"code":0}`), nil
		}
	})
	c := NewCoordinator(store, e, nil, nil)
	c.driveTransaction(ctx, tx.ID)
	got, _ := store.GetStep(t.Context(), step.ID)
	if got.Status != StepStatusCompensating || calls != 2 {
		t.Fatalf("step=%+v calls=%d", got, calls)
	}
	c.driveTransaction(t.Context(), tx.ID)
	got, _ = store.GetStep(t.Context(), step.ID)
	done, _ := store.GetTransaction(t.Context(), tx.ID)
	if calls != 3 || got.Status != StepStatusCompensated || done.Status != TxStatusFailed || done.LastError != tx.LastError {
		t.Fatalf("step=%+v tx=%+v calls=%d", got, done, calls)
	}
}
