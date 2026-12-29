package runs

import (
	"context"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"slices"
	"testing"
	"time"
)

func TestActionSessionKeepsOnlyRunSeatCapacity(t *testing.T) {
	now := time.Now().UTC()
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"legacy", "seat"} {
		if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: id, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		capability := "action.execute"
		if id == "seat" {
			capability = runseat.Capability
		}
		capacity := domain.Resources{CPUMillis: 1000, MemoryBytes: 1024, ScratchBytes: 1024}
		if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: id, Status: "active", Capabilities: []string{capability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci", "wasi"}, TrustLevels: []string{"verified"}}, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	a.AttachRunConnector(&RunConnector{})
	capability := a.capability(now)
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("seat capability contract: %v", err)
	}
	if slices.Contains(capability.Features, "action.execute") || !slices.Contains(capability.Features, runseat.Capability) || !slices.Contains(capability.Features, "action.exchange") {
		t.Fatalf("features: %v", capability.Features)
	}
	if len(capability.Workers) != 1 || capability.Workers[0].WorkerID != "seat" || !slices.Equal(capability.Workers[0].Features, []string{actionrun.WorkerFeatureRunSeat}) {
		t.Fatalf("workers: %+v", capability.Workers)
	}
	ack := refuseStart(&actionrun.ActionStart{Header: header("action_start", "msg-1"), RunID: "run-1", Executions: []actionrun.StartExecution{{TaskID: "attempt-1"}}})
	if !ack.Accepted || len(ack.Attempts) != 1 || ack.Attempts[0].Dispatched || ack.Attempts[0].Reason != "policy_refused" {
		t.Fatalf("legacy start: %+v", ack)
	}

	cancel := a.handleCancel(context.Background(), &actionrun.ActionCancel{Header: header("action_cancel", "msg-2"), RunID: "run-1", AttemptIDs: []string{"missing"}})
	if !cancel.Accepted || len(cancel.Attempts) != 1 || cancel.Attempts[0].Outcome != "not_found" {
		t.Fatalf("cancel: %+v", cancel)
	}
}
