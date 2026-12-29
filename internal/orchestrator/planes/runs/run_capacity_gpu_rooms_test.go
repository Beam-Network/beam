package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestSummaryListsTheGPUNodeBeyondTheRooms(t *testing.T) {
	now := time.Now().UTC()
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	join := func(id string, capacity domain.Resources) {
		if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: "node_" + id, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: "node_" + id, Status: "active",
			Capabilities: []string{runseat.Capability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}

	for index := range actionrun.MaxCapacityRooms {
		join(fmt.Sprintf("cpu_%02d", index), domain.Resources{CPUMillis: 32000, MemoryBytes: 512 * gib, ScratchBytes: 1024 * gib})
	}
	join("gpu_node", domain.Resources{CPUMillis: 32000, MemoryBytes: 128 * gib, ScratchBytes: 1024 * gib, GPUCount: 7, GPUModel: "NVIDIA RTX A6000", GPUVRAMBytes: 48 * gib})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, CapacityCeiling: DefaultCapacityCeiling()}
	a, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	a.AttachRunConnector(run)
	a.sharedAccepted.Store(true)

	capability := a.capabilityReport(now)
	summary := capability.Capacity
	if summary == nil || len(summary.Rooms) != actionrun.MaxCapacityRooms {
		t.Fatalf("summary rooms = %+v", summary)
	}
	for _, room := range summary.Rooms {
		if room.WorkerID == "gpu_node" {
			t.Fatal("the GPU node has the least free memory: it is no memory room")
		}
	}
	if len(summary.GPURooms) != 1 || summary.GPURooms[0].WorkerID != "gpu_node" || summary.GPURooms[0].GPU == nil || summary.GPURooms[0].GPU.Count != 7 {
		t.Fatalf("GPU rooms = %+v, want gpu_node with 7 free cards", summary.GPURooms)
	}

	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("the capability with GPU rooms is refused: %v", err)
	}
}
