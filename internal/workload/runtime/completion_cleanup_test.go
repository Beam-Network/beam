package runtime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type cleanupOrderingHandler struct {
	started chan struct{}
	finish  chan struct{}
}

func (h cleanupOrderingHandler) Kind() domain.Kind          { return domain.KindTransferMultipart }
func (h cleanupOrderingHandler) Validate(domain.Spec) error { return nil }
func (h cleanupOrderingHandler) Execute(context.Context, domain.Spec) (domain.Result, error) {
	close(h.started)
	<-h.finish
	return domain.Result{BytesProcessed: 42}, nil
}

func TestEngineCompletionWaitsForCleanupBeforeNotification(t *testing.T) {
	handler := cleanupOrderingHandler{started: make(chan struct{}), finish: make(chan struct{})}
	registry := NewRegistry()
	if err := registry.Register(handler); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := NewMemoryStore()
	engine, err := NewEngine("worker-1", []string{"transfer.multipart"}, registry, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	spec := domain.Spec{WorkloadID: "cleanup-work", AttemptID: "attempt-1",
		Identity: domain.Identity{WorkerID: "worker-1"}, Kind: domain.KindTransferMultipart, Class: domain.ClassJob,
		RequiredCapabilities: []string{"transfer.multipart"}, Resources: domain.Resources{MemoryBytes: 128},
		Lease: domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)}, Payload: json.RawMessage(`{"parts":[]}`)}
	if decision, err := engine.Offer(context.Background(), spec); err != nil || !decision.Accepted {
		t.Fatalf("offer decision=%+v err=%v", decision, err)
	}
	if err := engine.Commit(context.Background(), domain.Commit{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID,
		PlanVersion: 1, AssignmentToken: "opaque-token", AssignmentExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handler.started:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}

	engine.mu.Lock()
	locked := true
	defer func() {
		if locked {
			engine.mu.Unlock()
		}
	}()
	close(handler.finish)
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for governor.Snapshot().Reserved != (domain.Resources{}) {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("execution did not reach cleanup")
		}
	}
	select {
	case <-engine.ResultSaved():
		t.Fatal("stored-result notification preceded cleanup")
	default:
	}
	select {
	case <-engine.Results():
		t.Fatal("result notification preceded cleanup")
	default:
	}
	engine.mu.Unlock()
	locked = false
	select {
	case <-engine.ResultSaved():
	case <-time.After(time.Second):
		t.Fatal("stored-result notification missing after cleanup")
	}
	select {
	case result := <-engine.Results():
		if result.State != domain.StateCompleted || result.BytesProcessed != 42 {
			t.Fatalf("unexpected result: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("result notification missing after cleanup")
	}
	engine.mu.Lock()
	_, exists := engine.cancels[spec.Key()]
	engine.mu.Unlock()
	if exists {
		t.Fatal("completed execution retained its cancel entry")
	}
	if record, err := store.Get(spec.Key()); err != nil || record.Result == nil || record.Result.BytesProcessed != 42 {
		t.Fatalf("stored result changed: %+v %v", record, err)
	}
}
