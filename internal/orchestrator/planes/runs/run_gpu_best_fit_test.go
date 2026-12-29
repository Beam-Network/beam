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
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func gpuWorkers(t *testing.T, now time.Time, gpus ...int64) *RunConnector {
	t.Helper()
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range gpus {
		id := fmt.Sprintf("worker_g%d", count)
		node := fmt.Sprintf("node_g%d", count)
		if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: node, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		capacity := domain.Resources{CPUMillis: 32000, MemoryBytes: 256 * gib, ScratchBytes: 1024 * gib, GPUCount: count, GPUModel: "NVIDIA RTX A6000", GPUVRAMBytes: 48 * gib}
		if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: node, Status: "active",
			Capabilities: []string{runseat.Capability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func gpuOffer(id string, gpus int64) *runcontrol.SeatOffer {
	return &runcontrol.SeatOffer{RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "client", Lifetime: "task",
		Runtime: "oci", TrustLevel: "verified",
		Resources: runcontrol.ResourceRequest{CPUMillis: 4000, MemoryBytes: 8 * gib, ScratchBytes: 20 * gib, GPU: &actionrun.GPURequest{Count: gpus, Models: []string{"RTX A6000"}}},
		Seats:     []runcontrol.OfferSeat{{SeatID: "s0-" + id, ExecutionID: "x-s0-" + id, AttemptID: "s0-" + id + "-a1", Attempt: 1}}}
}

func TestGPUSeatsGoToTheSmallestWorkerThatHoldsThem(t *testing.T) {
	now := time.Now().UTC()
	run := gpuWorkers(t, now, 8, 1, 4)
	for _, step := range []struct {
		gpus   int64
		worker string
	}{{1, "worker_g1"}, {4, "worker_g4"}, {7, "worker_g8"}} {
		seats, err := run.provisionSeats(gpuOffer(fmt.Sprintf("gpus%d", step.gpus), step.gpus), now.Add(time.Minute))
		if err != nil || len(seats) != 1 || seats[0].workerID != step.worker {
			t.Fatalf("a %d-GPU seat: %v %v, want %s", step.gpus, seats, err, step.worker)
		}
	}

	if _, err := run.provisionSeats(gpuOffer("more", 1), now.Add(time.Minute)); err == nil {
		t.Fatal("a fourth seat was placed on a Worker that already holds one")
	}
}

func TestSeatWithoutGPUsKeepsTheSchedulersChoice(t *testing.T) {
	now := time.Now().UTC()
	run := gpuWorkers(t, now, 8, 1)
	offer := gpuOffer("cpu", 1)
	offer.Resources.GPU = nil
	seats, err := run.provisionSeats(offer, now.Add(time.Minute))
	if err != nil || len(seats) != 1 {
		t.Fatalf("a CPU seat: %v %v", seats, err)
	}
}
