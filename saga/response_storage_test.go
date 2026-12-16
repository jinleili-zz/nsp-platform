package saga

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jinleili-zz/nsp-platform/saga/observer"
)

func TestResponseOutsideJSONBRange(t *testing.T) {
	for _, tc := range []struct {
		name, body, kind string
		want             any
	}{
		{"zero", `{"code":0,"value":"a\u0000b"}`, "string", "a\x00b"},
		{"large exponent", `{"code":0,"value":1e150000}`, "string", json.Number("1e150000")},
		{"literal escape", `{"code":0,"value":"a\\u0000b"}`, "object", `a\u0000b`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, tx, step := runtimeFixture(t, StepStatusPending)
			execTestSQL(t, s.db, "UPDATE saga_steps SET step_type='sync',max_retry=1")
			ctx := t.Context()
			calls := 0
			e := newExecutorWithResponder(s, func(*http.Request) (*http.Response, error) {
				calls++
				return newJSONResponse(200, tc.body), nil
			})
			c := NewCoordinator(s, e, nil, nil)
			for range 3 {
				c.driveTransaction(ctx, tx.ID)
			}
			end, err := s.GetTransaction(ctx, tx.ID)
			if err != nil || end.Status != TxStatusSucceeded || calls != 1 {
				t.Fatalf("calls=%d transaction=%+v err=%v", calls, end, err)
			}
			var kind string
			if err := s.db.QueryRow("SELECT jsonb_typeof(action_response) FROM saga_steps").Scan(&kind); err != nil || kind != tc.kind {
				t.Fatalf("JSONB kind %q: %v", kind, err)
			}
			saved, err := s.GetStep(ctx, step.ID)
			if err != nil || saved.ActionResponse["value"] != tc.want {
				t.Fatalf("step=%+v err=%v", saved, err)
			}
			detail, err := observer.NewReader(s.db).GetTransactionDetail(ctx, tx.ID)
			if err != nil || detail == nil || len(detail.Steps) != 1 {
				t.Fatalf("detail=%+v err=%v", detail, err)
			}
			var body map[string]any
			if err := decodeJSON(detail.Steps[0].ActionResponse, &body); err != nil || body["value"] != tc.want {
				t.Fatalf("observer response=%v err=%v", body, err)
			}
		})
	}
}

func TestAsyncResponseOutsideJSONBRange(t *testing.T) {
	s, tx, step := runtimeFixture(t, StepStatusRunning)
	ctx := t.Context()
	accepted := map[string]any{"id": "a\x00b"}
	if err := s.recordActionResult(ctx, step.ID, accepted); err != nil {
		t.Fatal(err)
	}
	steps, err := s.GetSteps(ctx, tx.ID)
	if err != nil || len(steps) != 1 || steps[0].ActionResponse["id"] != accepted["id"] {
		t.Fatalf("steps=%+v err=%v", steps, err)
	}
	if err := s.completeAction(ctx, step, steps[0].ActionResponse, newPollTask(tx, step)); err != nil {
		t.Fatal(err)
	}
	if err := s.completePoll(ctx, claimOne(t, s), StepStatusSucceeded, "", map[string]any{"value": "x\x00y"}, 1); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetStep(ctx, step.ID)
	if err != nil || got.Status != StepStatusSucceeded || got.PollCount != 1 || got.ActionResponse["value"] != "x\x00y" {
		t.Fatalf("step=%+v err=%v", got, err)
	}
}
