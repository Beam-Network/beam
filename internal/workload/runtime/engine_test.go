package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type testHandler struct {
	kind domain.Kind
	err  error
}

func (h testHandler) Kind() domain.Kind          { return h.kind }
func (h testHandler) Validate(domain.Spec) error { return nil }
func (h testHandler) Execute(context.Context, domain.Spec) (domain.Result, error) {
	return domain.Result{BytesProcessed: 42}, h.err
}

func TestEngineOfferCommitComplete(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(testHandler{kind: domain.KindTransferMultipart}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := NewMemoryStore()
	engine, err := NewEngine("worker-1", []string{"transfer.multipart"}, registry, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	spec := domain.Spec{
		WorkloadID: "work-1", AttemptID: "attempt-1",
		Identity: domain.Identity{WorkerID: "worker-1"},
		Kind:     domain.KindTransferMultipart, Class: domain.ClassJob,
		RequiredCapabilities: []string{"transfer.multipart"},
		Resources:            domain.Resources{MemoryBytes: 128},
		Lease:                domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)},
		Payload:              json.RawMessage(`{"parts":[]}`),
	}
	decision, err := engine.Offer(context.Background(), spec)
	if err != nil || !decision.Accepted {
		t.Fatalf("offer decision=%+v err=%v", decision, err)
	}
	commit := domain.Commit{
		WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID,
		PlanVersion: 1, AssignmentToken: "opaque-token",
		AssignmentExpiresAt: time.Now().Add(time.Minute),
	}
	if err := engine.Commit(context.Background(), commit); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-engine.Results():
		if result.State != domain.StateCompleted || result.BytesProcessed != 42 {
			t.Fatalf("unexpected result: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for workload result")
	}
	select {
	case <-engine.ResultSaved():
	default:
		t.Fatal("stored result was not signalled")
	}
	if record, err := store.Get(spec.Key()); err != nil || record.Result == nil {
		t.Fatalf("signalled result is not in the store: %+v %v", record, err)
	}
	if err := engine.Commit(context.Background(), commit); err != nil {
		t.Fatalf("idempotent commit replay failed: %v", err)
	}
	if governor.Snapshot().Reserved != (domain.Resources{}) {
		t.Fatal("resources were not released")
	}
}

func TestEngineRejectsWrongWorkerAndMissingCapability(t *testing.T) {
	registry := NewRegistry()
	_ = registry.Register(testHandler{kind: domain.KindActionExecute})
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	engine, _ := NewEngine("worker-1", nil, registry, governor, NewMemoryStore())
	spec := domain.Spec{
		WorkloadID: "work", AttemptID: "attempt",
		Identity: domain.Identity{WorkerID: "worker-2"},
		Kind:     domain.KindActionExecute, Class: domain.ClassJob,
		Lease:   domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)},
		Payload: json.RawMessage(`{}`),
	}
	_, err := engine.Offer(context.Background(), spec)
	if !errors.Is(err, ErrWrongWorker) {
		t.Fatalf("error = %v, want wrong worker", err)
	}
	spec.Identity.WorkerID = "worker-1"
	spec.RequiredCapabilities = []string{"action.execute"}
	_, err = engine.Offer(context.Background(), spec)
	if !errors.Is(err, ErrCapabilityMissing) {
		t.Fatalf("error = %v, want missing capability", err)
	}
}

func TestEngineClassifiesLeaseBoundaryErrorsWithoutContextTimer(t *testing.T) {
	expires := time.Date(2026, 10, 4, 16, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		completed time.Time
		lease     time.Time
		cancelled bool
		state     domain.State
		code      string
	}{
		{"before lease is a failure", expires.Add(-time.Nanosecond), expires, false, domain.StateFailed, "execution_failed"},
		{"exact lease boundary is expired", expires, expires, false, domain.StateExpired, "lease_expired"},
		{"after lease is expired", expires.Add(time.Nanosecond), expires, false, domain.StateExpired, "lease_expired"},
		{"missing lease is a failure", expires, time.Time{}, false, domain.StateFailed, "execution_failed"},
		{"explicit cancellation remains cancelled", expires, expires, true, domain.StateCancelled, "cancelled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.Register(testHandler{kind: domain.KindRoomMessage, err: errors.New("direct room message session expired")}); err != nil {
				t.Fatal(err)
			}
			governor, _ := resources.NewGovernor(domain.Resources{})
			store := NewMemoryStore()
			engine, err := NewEngine("worker-1", []string{"room.message"}, registry, governor, store)
			if err != nil {
				t.Fatal(err)
			}
			engine.now = func() time.Time { return test.completed }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelled {
				cancel()
			}
			record := Record{Spec: domain.Spec{WorkloadID: "lease-race", AttemptID: "attempt-1", Kind: domain.KindRoomMessage,
				Lease: domain.Lease{AssignmentExpiresAt: test.lease}}}
			if err := store.Create(record); err != nil {
				t.Fatal(err)
			}
			engine.execute(ctx, record)
			result := <-engine.Results()
			if result.State != test.state || result.ErrorCode != test.code {
				t.Fatalf("result state=%s code=%s, want %s/%s", result.State, result.ErrorCode, test.state, test.code)
			}
			persisted, err := store.Get(record.Spec.Key())
			if err != nil || persisted.State != test.state || persisted.Result.ErrorCode != test.code {
				t.Fatalf("durable result lost classification: %+v, %v", persisted, err)
			}
		})
	}
}
