package saga

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jinleili-zz/nsp-platform/auth"
)

type submitCredentialLookup func(context.Context, string) (*auth.Credential, error)

func (f submitCredentialLookup) GetByAK(ctx context.Context, ak string) (*auth.Credential, error) {
	return f(ctx, ak)
}

func TestSubmitOnceReplayBeforeCredentialValidation(t *testing.T) {
	unavailable := errors.New("credential store unavailable")
	for _, tc := range []struct {
		name string
		err  error
	}{{"disabled", nil}, {"unavailable", unavailable}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := newRegressionStore()
			creds := auth.NewMemoryStore([]*auth.Credential{{AccessKey: "signed", Enabled: true}})
			e := &Engine{config: &Config{CredentialStore: creds}, store: store, coordinator: NewCoordinator(store, nil, nil, nil)}
			def := &SagaDefinition{Steps: []Step{{Type: StepTypeSync}, {Type: StepTypeSync, AuthAK: "signed"}}}
			id, err := e.SubmitOnce(ctx, "original", def)
			if err != nil || id == "" {
				t.Fatalf("first submission: %q %v", id, err)
			}

			calls := 0
			e.config.CredentialStore = submitCredentialLookup(func(context.Context, string) (*auth.Credential, error) {
				calls++
				return &auth.Credential{Enabled: false}, tc.err
			})
			def.ID = ""
			if got, err := e.SubmitOnce(ctx, "original", def); err != nil || got != id || def.ID != id {
				t.Fatalf("replay: id=%q def.ID=%q err=%v", got, def.ID, err)
			}
			def.ID, def.Name = "unchanged", "different"
			if got, err := e.SubmitOnce(ctx, "original", def); !errors.Is(err, ErrSagaDefinitionConflict) || got != "" || def.ID != "unchanged" {
				t.Fatalf("conflict: id=%q def.ID=%q err=%v", got, def.ID, err)
			}
			if calls != 0 {
				t.Fatalf("replay and conflict made %d credential lookups", calls)
			}
			if got, err := e.SubmitOnce(ctx, "new", def); err == nil || got != "" || def.ID != "unchanged" || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("new key: id=%q def.ID=%q err=%v", got, def.ID, err)
			}
			if calls != 1 || len(store.txs) != 1 || len(e.coordinator.taskQueue) != 1 {
				t.Fatalf("lookups=%d transactions=%d queued=%d", calls, len(store.txs), len(e.coordinator.taskQueue))
			}
		})
	}
}

type unavailableKeyStore struct {
	*regressionStore
	err error
}

func (s *unavailableKeyStore) GetTransactionByExternalKey(context.Context, string) (*Transaction, error) {
	return nil, s.err
}

func TestSubmitOnceLookupFailure(t *testing.T) {
	store := &unavailableKeyStore{newRegressionStore(), errors.New("lookup failed")}
	creds := auth.NewMemoryStore([]*auth.Credential{{AccessKey: "signed", Enabled: true}})
	e := &Engine{config: &Config{CredentialStore: creds}, store: store, coordinator: NewCoordinator(store, nil, nil, nil)}
	def := &SagaDefinition{ID: "unchanged", Steps: []Step{{Type: StepTypeSync, AuthAK: "signed"}}}
	if id, err := e.SubmitOnce(t.Context(), "key", def); !errors.Is(err, store.err) || id != "" || def.ID != "unchanged" || len(store.txs) != 0 {
		t.Fatalf("id=%q def.ID=%q transactions=%d err=%v", id, def.ID, len(store.txs), err)
	}
	// Neither path needs a preflight lookup.
	if _, err := e.Submit(t.Context(), def); err != nil {
		t.Fatal(err)
	}
	def.Steps[0].AuthAK = ""
	if _, err := e.SubmitOnce(t.Context(), "unsigned", def); err != nil {
		t.Fatal(err)
	}
}

// Hold the first caller in credential validation until the second has committed.
// Both see a missing key, so the first must resolve the unique-index conflict.
func TestSubmitOnceConcurrentSignedSubmission(t *testing.T) {
	e := newTestEngine(t, "concurrent")
	defer e.db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	validating, resume := make(chan struct{}), make(chan struct{})
	e.config.CredentialStore = submitCredentialLookup(func(ctx context.Context, ak string) (*auth.Credential, error) {
		select {
		case <-validating:
		default:
			close(validating)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &auth.Credential{AccessKey: ak, Enabled: true}, nil
	})
	first := &SagaDefinition{Steps: []Step{{Type: StepTypeSync, AuthAK: "signed"}}}
	second := *first
	done := make(chan error, 1)
	go func() {
		_, err := e.SubmitOnce(ctx, "same", first)
		done <- err
	}()
	select {
	case <-validating:
	case err := <-done:
		t.Fatalf("first submission skipped validation: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	id, err := e.SubmitOnce(ctx, "same", &second)
	close(resume)
	firstErr := <-done
	if err != nil || firstErr != nil || id == "" || first.ID != id || second.ID != id || len(e.coordinator.taskQueue) != 1 {
		t.Fatalf("first=%q (%v), second=%q (%v), queued=%d", first.ID, firstErr, second.ID, err, len(e.coordinator.taskQueue))
	}
}
