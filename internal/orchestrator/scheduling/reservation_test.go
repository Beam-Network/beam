package scheduling

import (
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func equalWorkers(t *testing.T, now time.Time, bandwidth int64) *registry.Registry {
	t.Helper()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	for _, workerID := range []string{"worker-a", "worker-b"} {
		_ = orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: workerID, NodeID: "node-" + workerID}, now)
		report(t, orchestratorRegistry, workerID, bandwidth, now)
	}
	return orchestratorRegistry
}

func report(t *testing.T, orchestratorRegistry *registry.Registry, workerID string, bandwidth int64, at time.Time) {
	t.Helper()
	if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: workerID, NodeID: "node-" + workerID, Status: "active", Capabilities: []string{"transfer.multipart"},
		Available: workload.Resources{BandwidthMbps: bandwidth}, ObservedAt: at,
	}, at); err != nil {
		t.Fatal(err)
	}
}

var transferRequest = Request{RequiredCapabilities: []string{"transfer.multipart"}, Resources: workload.Resources{BandwidthMbps: 1}}

func TestReserveSpreadsPlacementsBetweenReports(t *testing.T) {
	now := time.Now()
	scheduler := New(equalWorkers(t, now, 10))
	var placed []string
	for _, key := range []string{"task-1", "task-2", "task-3", "task-4"} {
		placement, err := scheduler.Reserve(key, transferRequest, now)
		if err != nil {
			t.Fatal(err)
		}
		placed = append(placed, placement.WorkerID)
	}
	if placed[0] == placed[1] || placed[1] == placed[2] || placed[2] == placed[3] {
		t.Fatalf("placements between reports did not spread: %v", placed)
	}
	first, _ := scheduler.Select(transferRequest, now)
	second, _ := scheduler.Select(transferRequest, now)
	if first.WorkerID != second.WorkerID {
		t.Fatalf("Select reserved capacity: %s then %s", first.WorkerID, second.WorkerID)
	}
}

func TestReportAndReleaseClearReservations(t *testing.T) {
	now := time.Now()
	orchestratorRegistry := equalWorkers(t, now, 10)
	scheduler := New(orchestratorRegistry)
	reserved, err := scheduler.Reserve("task-1", transferRequest, now)
	if err != nil {
		t.Fatal(err)
	}
	other := "worker-a"
	if reserved.WorkerID == "worker-a" {
		other = "worker-b"
	}
	if next, _ := scheduler.Select(transferRequest, now); next.WorkerID != other {
		t.Fatalf("selected %s right after reserving it", next.WorkerID)
	}
	report(t, orchestratorRegistry, reserved.WorkerID, 10, now.Add(time.Second))
	if next, _ := scheduler.Select(transferRequest, now.Add(time.Second)); next.WorkerID != other {
		t.Fatalf("a report inside the settle window cleared the reservation; selected %s", next.WorkerID)
	}
	later := now.Add(reservationSettle + time.Second)
	report(t, orchestratorRegistry, reserved.WorkerID, 10, later)
	report(t, orchestratorRegistry, other, 10, later)
	if next, _ := scheduler.Select(transferRequest, later); next.WorkerID != "worker-a" {
		t.Fatalf("a later report did not clear the reservation; selected %s", next.WorkerID)
	}

	scheduler = New(equalWorkers(t, now, 10))
	reserved, _ = scheduler.Reserve("task-2", transferRequest, now)
	scheduler.Release("task-2")
	if next, _ := scheduler.Select(transferRequest, now); next.WorkerID != reserved.WorkerID {
		t.Fatalf("Release kept the reservation; selected %s", next.WorkerID)
	}
}

func TestReserveFallsBackToReportedCapacity(t *testing.T) {
	now := time.Now()
	scheduler := New(equalWorkers(t, now, 1))
	for _, key := range []string{"task-1", "task-2", "task-3"} {
		if _, err := scheduler.Reserve(key, transferRequest, now); err != nil {
			t.Fatalf("%s: reservations alone refused a reported Worker: %v", key, err)
		}
	}
	scheduler.Hold("worker-a", "task-4", workload.Resources{BandwidthMbps: 1}, now)
	if len(scheduler.pending["worker-a"]) == 0 {
		t.Fatal("Hold did not count the placement")
	}
}

func TestFitsCountsPendingAndExtra(t *testing.T) {
	now := time.Now()
	scheduler := New(equalWorkers(t, now, 10))
	request := Request{RequiredCapabilities: []string{"transfer.multipart"}, Resources: workload.Resources{BandwidthMbps: 4}}
	if !scheduler.Fits("worker-a", request, workload.Resources{BandwidthMbps: 6}, now) {
		t.Fatal("4 + 6 of 10 does not fit")
	}
	if scheduler.Fits("worker-a", request, workload.Resources{BandwidthMbps: 7}, now) {
		t.Fatal("4 + 7 of 10 fits")
	}
	scheduler.Hold("worker-a", "held", workload.Resources{BandwidthMbps: 5}, now)
	if scheduler.Fits("worker-a", request, workload.Resources{BandwidthMbps: 2}, now) {
		t.Fatal("a held placement is not counted")
	}
	if scheduler.Fits("worker-z", request, workload.Resources{}, now) {
		t.Fatal("an unknown Worker fits")
	}
}
