package dispatch

import (
	"context"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	domain "github.com/Beam-Network/beam/internal/workload/domain"
)

func TestResultFreesItsResourcesBeforeTheNextReport(t *testing.T) {
	start := time.Now().UTC()
	clock := start
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1", CreatedAt: start})
	if err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: start}, start); err != nil {
		t.Fatal(err)
	}
	observe := func(availableCPU int64) {
		t.Helper()
		if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
			Status: "active", Capabilities: []string{"action.execute"}, ObservedAt: clock,
			Total:     domain.Resources{CPUMillis: 4000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30},
			Available: domain.Resources{CPUMillis: availableCPU, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30}}, clock); err != nil {
			t.Fatal(err)
		}
	}
	observe(4000)
	service, err := NewService(Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return clock }}, orchestratorRegistry,
		&fakeControl{connected: true}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterSink(SourceStudio, &fakeSink{})
	spec := testSpec(start)
	spec.Resources = domain.Resources{CPUMillis: 3000, MemoryBytes: 1 << 20}
	clock = start.Add(time.Second)
	if _, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "seat", Spec: spec}); err != nil {
		t.Fatal(err)
	}
	clock = start.Add(5 * time.Second)
	observe(1000)
	seat := domain.Resources{CPUMillis: 1500}
	clock = start.Add(6 * time.Second)
	if _, err := service.SelectWorker([]string{"action.execute"}, seat, nil); err == nil {
		t.Fatal("1,000 m free by the last report: the seat does not fit")
	}
	clock = start.Add(7 * time.Second)
	if err := service.HandleWorkerResult(context.Background(), domain.Result{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID,
		State: domain.StateCompleted, CompletedAt: clock}, clock); err != nil {
		t.Fatal(err)
	}
	clock = start.Add(8 * time.Second)
	if placement, err := service.SelectWorker([]string{"action.execute"}, seat, nil); err != nil || placement.WorkerID != "worker-1" {
		t.Fatalf("the ended workload's 3,000 m are free before the next report: %+v %v", placement, err)
	}
}
