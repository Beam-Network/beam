package scheduling

import (
	"errors"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func reservedRegistry(t *testing.T, now time.Time) *registry.Registry {
	t.Helper()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []struct {
		workerID, reservation string
		memory                int64
	}{{"worker-open", "", 8 << 30}, {"worker-reserved", "beamify", 64 << 30}} {
		if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: candidate.workerID,
			NodeID: "node-" + candidate.workerID, Reservation: candidate.reservation}, now); err != nil {
			t.Fatal(err)
		}
		if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID,
			Status: "active", Capabilities: []string{"run.seat"}, Available: workload.Resources{CPUMillis: 4000, MemoryBytes: candidate.memory},
			ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	return workers
}

func TestReservedWorkerTakesOnlyItsReservation(t *testing.T) {
	now := time.Now()
	workers := reservedRegistry(t, now)
	scheduler := New(workers)
	request := Request{RequiredCapabilities: []string{"run.seat"}, Resources: workload.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}

	placement, err := scheduler.Select(request, now)
	if err != nil || placement.WorkerID != "worker-open" {
		t.Fatalf("an open request went to %q (%v), want worker-open", placement.WorkerID, err)
	}
	rejected := false
	for _, rejection := range placement.Rejected {
		rejected = rejected || (rejection.WorkerID == "worker-reserved" && rejection.Reason == "reserved for beamify")
	}
	if !rejected {
		t.Fatalf("rejections %+v do not name the reservation", placement.Rejected)
	}
	if scheduler.Fits("worker-reserved", request, workload.Resources{}, now) {
		t.Fatal("the reserved Worker fits an open request")
	}

	request.Reservation = "beamify"
	if placement, err = scheduler.Select(request, now); err != nil || placement.WorkerID != "worker-reserved" {
		t.Fatalf("a beamify request went to %q (%v), want worker-reserved", placement.WorkerID, err)
	}
	if !scheduler.Fits("worker-reserved", request, workload.Resources{}, now) {
		t.Fatal("the reserved Worker does not fit its own reservation")
	}

	request.Reservation = "other"
	request.ExcludedWorkerIDs = []string{"worker-open"}
	if _, err = scheduler.Select(request, now); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("another reservation reached the beamify Worker: %v", err)
	}
}

func TestReservationEndsWithANewMembership(t *testing.T) {
	now := time.Now()
	workers := reservedRegistry(t, now)
	if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: "worker-reserved", NodeID: "node-worker-reserved"},
		now); err != nil {
		t.Fatal(err)
	}
	placement, err := New(workers).Select(Request{RequiredCapabilities: []string{"run.seat"},
		Resources: workload.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}, now)
	if err != nil || placement.WorkerID != "worker-reserved" {
		t.Fatalf("the released Worker is not chosen by free capacity: %q (%v)", placement.WorkerID, err)
	}
	if manifest := workers.Manifest(now, time.Minute, nil); manifest.Available.MemoryBytes != 72<<30 {
		t.Fatalf("the manifest counts %d bytes free, want both Workers", manifest.Available.MemoryBytes)
	}
}

func TestMembershipReservationName(t *testing.T) {
	now := time.Now()
	for reservation, valid := range map[string]bool{"": true, "beamify": true, "team-a2": true, "Beamify": false, "1st": false,
		"beamify reserved": false, "a-very-long-reservation-name-over-32": false} {
		err := orchestratordomain.Membership{OrchestratorID: "o", WorkerID: "w", Reservation: reservation}.Validate(now)
		if (err == nil) != valid {
			t.Fatalf("reservation %q: %v, want valid=%v", reservation, err, valid)
		}
	}
	workers := reservedRegistry(t, now)
	if manifest := workers.Manifest(now, time.Minute, nil); manifest.Available.MemoryBytes != 8<<30 {
		t.Fatalf("the manifest counts %d bytes free, want the open Worker only", manifest.Available.MemoryBytes)
	}
}
