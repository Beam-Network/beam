package runtime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestReconcileExpiresUncommittedReservation(t *testing.T) {
	handlers := NewRegistry()
	if err := handlers.Register(successHandler{}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 2048})
	store := NewMemoryStore()
	engine, err := NewEngine("worker-1", []string{"action.execute"}, handlers, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	spec := domain.Spec{
		WorkloadID: "expires-1", AttemptID: "attempt-1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindActionExecute, Class: domain.ClassJob, RequiredCapabilities: []string{"action.execute"},
		Resources: domain.Resources{MemoryBytes: 1024},
		Lease:     domain.Lease{OfferExpiresAt: time.Now().Add(20 * time.Millisecond)}, Payload: json.RawMessage(`{}`),
	}
	if _, err := engine.Offer(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go engine.Reconcile(ctx, 5*time.Millisecond)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		record, _ := store.Get(spec.Key())
		if record.State == domain.StateExpired {
			if governor.Snapshot().Reserved.MemoryBytes != 0 {
				t.Fatal("expired offer still holds resources")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("reservation did not expire")
}
