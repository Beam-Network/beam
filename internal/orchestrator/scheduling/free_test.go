package scheduling

import (
	"errors"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func seatWorker(t *testing.T, total, available int64, at time.Time) *registry.Registry {
	t.Helper()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	_ = orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: "worker-a", NodeID: "node-worker-a"}, at)
	reportCPU(t, orchestratorRegistry, total, available, at)
	return orchestratorRegistry
}

func reportCPU(t *testing.T, orchestratorRegistry *registry.Registry, total, available int64, at time.Time) {
	t.Helper()
	if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: "worker-a", NodeID: "node-worker-a", Status: "active", Capabilities: []string{"run.seat"},
		Total: workload.Resources{CPUMillis: total}, Available: workload.Resources{CPUMillis: available}, ObservedAt: at,
	}, at); err != nil {
		t.Fatal(err)
	}
}

func seatRequest(cpu int64) Request {
	return Request{RequiredCapabilities: []string{"run.seat"}, Resources: workload.Resources{CPUMillis: cpu}}
}

func TestFreeCountsAnEndedWorkloadUntilTheNextReport(t *testing.T) {
	start := time.Now()
	orchestratorRegistry := seatWorker(t, 4000, 1000, start)
	scheduler := New(orchestratorRegistry)
	if _, err := scheduler.Select(seatRequest(1500), start.Add(4*time.Second)); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("a running 3,000 m seat leaves 1,000 m: %v", err)
	}
	scheduler.Free("worker-a", "seat/attempt-1", workload.Resources{CPUMillis: 3000}, start.Add(5*time.Second))
	if placement, err := scheduler.Select(seatRequest(1500), start.Add(6*time.Second)); err != nil || placement.WorkerID != "worker-a" {
		t.Fatalf("the ended seat's CPU is free before the next report: %+v %v", placement, err)
	}

	reportCPU(t, orchestratorRegistry, 4000, 1000, start.Add(10*time.Second))
	if _, err := scheduler.Select(seatRequest(1500), start.Add(11*time.Second)); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("a report after the end replaces the freed CPU: %v", err)
	}
}

func TestFreeOfAnUnreportedPlacementOnlyForgetsIt(t *testing.T) {
	start := time.Now()
	orchestratorRegistry := seatWorker(t, 0, 4000, start)
	scheduler := New(orchestratorRegistry)
	scheduler.Hold("worker-a", "seat/attempt-1", workload.Resources{CPUMillis: 3000}, start.Add(time.Second))
	if scheduler.Fits("worker-a", seatRequest(1500), workload.Resources{}, start.Add(2*time.Second)) {
		t.Fatal("the held seat counts until its Worker reports it")
	}
	scheduler.Free("worker-a", "seat/attempt-1", workload.Resources{CPUMillis: 3000}, start.Add(3*time.Second))
	if !scheduler.Fits("worker-a", seatRequest(4000), workload.Resources{}, start.Add(4*time.Second)) ||
		scheduler.Fits("worker-a", seatRequest(4001), workload.Resources{}, start.Add(4*time.Second)) {
		t.Fatal("after its end the Worker has its reported 4,000 m, no more")
	}
}

func TestFreeAddsNothingToAReportReadAfterTheResult(t *testing.T) {
	start := time.Now()
	scheduler := New(seatWorker(t, 0, 4000, start))
	scheduler.Free("worker-a", "seat/attempt-1", workload.Resources{CPUMillis: 3000}, start.Add(-time.Second))
	if scheduler.Fits("worker-a", seatRequest(4001), workload.Resources{}, start.Add(time.Second)) {
		t.Fatal("the report read after the result already counts the freed CPU")
	}
}

func TestFreeAddsToAReportReadJustBeforeTheResult(t *testing.T) {
	start := time.Now()
	scheduler := New(seatWorker(t, 0, 1000, start))
	scheduler.Free("worker-a", "seat/attempt-1", workload.Resources{CPUMillis: 3000}, start.Add(100*time.Millisecond))
	if !scheduler.Fits("worker-a", seatRequest(4000), workload.Resources{}, start.Add(time.Second)) {
		t.Fatal("1,000 m reported plus 3,000 m freed after the report")
	}
}

func TestFreedNeverExceedsTheTotal(t *testing.T) {
	start := time.Now()
	scheduler := New(seatWorker(t, 4000, 2000, start))
	scheduler.Free("worker-a", "seat/attempt-1", workload.Resources{CPUMillis: 3000}, start.Add(5*time.Second))
	now := start.Add(6 * time.Second)
	if !scheduler.Fits("worker-a", seatRequest(4000), workload.Resources{}, now) || scheduler.Fits("worker-a", seatRequest(4001), workload.Resources{}, now) {
		t.Fatal("2,000 m reported and 3,000 m freed is the 4,000 m total")
	}
}
