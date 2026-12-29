package dispatch

import (
	"context"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func twoWorkerService(t *testing.T, now time.Time, control Control) *Service {
	t.Helper()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for index, worker := range []string{"worker-1", "worker-2"} {
		node := "node-" + worker
		if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: worker,
			NodeID: node, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: worker, NodeID: node,
			Status: "active", Capabilities: []string{"action.execute"}, ObservedAt: now,
			Available: domain.Resources{CPUMillis: int64(4000 - index*1000), MemoryBytes: 1 << 30, ScratchBytes: 1 << 30}}, now); err != nil {
			t.Fatal(err)
		}
	}
	service, err := NewService(Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }}, orchestratorRegistry, control, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestDispatchSkipsWorkerWithoutLiveSession(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true, disconnected: map[string]bool{"worker-1": true}}
	record, err := twoWorkerService(t, now, control).Dispatch(context.Background(), DispatchRequest{
		Source: SourceStudio, ExternalID: "studio-event", Spec: testSpec(now)})
	if err != nil {
		t.Fatal(err)
	}
	if record.WorkerID != "worker-2" || len(control.offeredTo) != 1 || control.offeredTo[0] != "worker-2" {
		t.Fatalf("worker=%q offered_to=%v", record.WorkerID, control.offeredTo)
	}
}

func TestDispatchRetriesWhenEveryWorkerIsDisconnected(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true, disconnected: map[string]bool{"worker-1": true, "worker-2": true}}
	record, err := twoWorkerService(t, now, control).Dispatch(context.Background(), DispatchRequest{
		Source: SourceStudio, ExternalID: "studio-event", Spec: testSpec(now)})
	if err == nil {
		t.Fatal("dispatch succeeded without a connected Worker")
	}
	if record.State == StateRejected || control.offers != 0 {
		t.Fatalf("state=%q offers=%d, want a retryable refusal", record.State, control.offers)
	}
}

func TestSettledTaskKeepsUndeliveredResults(t *testing.T) {
	now := time.Now().UTC()
	result := &domain.Result{State: domain.StateCompleted}
	expired := domain.Spec{Lease: domain.Lease{OfferExpiresAt: now.Add(-expiredOfferRetention - time.Minute)}}
	fresh := domain.Spec{Lease: domain.Lease{OfferExpiresAt: now.Add(-time.Minute)}}
	for _, test := range []struct {
		name   string
		record Record
		want   bool
	}{
		{"delivered result", Record{State: StateCompleted, Result: result, UpstreamDelivered: true}, true},
		{"undelivered result", Record{State: StateCompleted, Result: result}, false},
		{"undelivered failure", Record{State: StateFailed, Result: result}, false},
		{"rejection without result", Record{State: StateRejected}, true},
		{"expired offer", Record{State: StateOffered, Spec: expired}, true},
		{"recently expired offer", Record{State: StateOffered, Spec: fresh}, false},
		{"running", Record{State: StateRunning, Spec: expired}, false},
	} {
		if got := settledTask(test.record, now); got != test.want {
			t.Fatalf("%s: settled=%v, want %v", test.name, got, test.want)
		}
	}
}
