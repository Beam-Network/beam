package control

import (
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func TestAcceptRestoresDurableWorkerPlanVersion(t *testing.T) {
	now := time.Now().UTC()
	worker := workload.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: worker.OrchestratorID, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: worker.OrchestratorID,
		WorkerID: worker.WorkerID, NodeID: worker.NodeID, Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: worker.WorkerID,
		NodeID: worker.NodeID, Status: "active", ObservedAt: now, PlanVersion: 7}, now); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(worker.OrchestratorID, workerRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	welcome, err := service.Accept(WorkerHello{Identity: worker, ProtocolVersion: ProtocolVersion, LastPlanVersion: 0})
	if err != nil {
		t.Fatal(err)
	}
	if welcome.CurrentPlanVersion != 7 {
		t.Fatalf("restored plan version = %d, want 7", welcome.CurrentPlanVersion)
	}
	if err := service.Heartbeat(worker, nil, "active", "", "", nil, nil, workload.Resources{}, workload.Resources{}, welcome.CurrentPlanVersion, Measurements{}); err != nil {
		t.Fatalf("restored heartbeat was rejected: %v", err)
	}
}

func TestHeartbeatIgnoresCapabilitiesWithoutManifest(t *testing.T) {
	now := time.Now().UTC()
	worker := workload.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: worker.OrchestratorID, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: worker.OrchestratorID,
		WorkerID: worker.WorkerID, NodeID: worker.NodeID, Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(worker.OrchestratorID, workerRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Heartbeat(worker, nil, "active", "", "",
		[]string{contracts.TransferMultipartCapability, contracts.RoomTransferCapability}, nil,
		workload.Resources{}, workload.Resources{}, 1, Measurements{}); err != nil {
		t.Fatal(err)
	}
	observation, ok := workerRegistry.Observation(worker.WorkerID)
	if !ok {
		t.Fatal("worker observation was not recorded")
	}
	if len(observation.Capabilities) != 0 {
		t.Fatalf("manifest-less capabilities=%v, want none", observation.Capabilities)
	}
}

func TestHeartbeatUsesCanonicalWorkerCapabilityManifest(t *testing.T) {
	now := time.Now().UTC()
	worker := workload.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: "node-1"}
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: worker.OrchestratorID, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: worker.OrchestratorID,
		WorkerID: worker.WorkerID, NodeID: worker.NodeID, Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(worker.OrchestratorID, workerRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	manifest := contracts.NewWorkerCapabilityManifest(worker.WorkerID, "0.2.0",
		[]string{contracts.RoomTransferCapability, contracts.TransferMultipartCapability}, 1, 1, now)
	if err := service.Heartbeat(worker, nil, "active", "", "", nil, &manifest,
		workload.Resources{}, workload.Resources{}, 1, Measurements{}); err != nil {
		t.Fatal(err)
	}
	observation, ok := workerRegistry.Observation(worker.WorkerID)
	if !ok {
		t.Fatal("worker observation was not recorded")
	}
	if len(observation.Capabilities) != 2 ||
		observation.Capabilities[0] != contracts.RoomTransferCapability ||
		observation.Capabilities[1] != contracts.TransferMultipartCapability {
		t.Fatalf("canonical capabilities=%v", observation.Capabilities)
	}
}
