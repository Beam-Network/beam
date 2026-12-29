package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"slices"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func reservedWorkers(t *testing.T, now time.Time, reservations map[string]string) (*ActionConnector, *RunConnector, *registry.Registry) {
	t.Helper()
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for name, reservation := range reservations {
		id, node := "worker_"+name, "node_"+name
		if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: node, Status: "active", JoinedAt: now,
			Reservation: reservation}, now); err != nil {
			t.Fatal(err)
		}
		memory := 256 * gib
		if reservation != "" {
			memory = 64 * gib
		}
		capacity := domain.Resources{CPUMillis: 32000, MemoryBytes: memory, ScratchBytes: 1024 * gib, GPUCount: 1, GPUModel: "NVIDIA RTX A6000",
			GPUVRAMBytes: 48 * gib}
		if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: node, Status: "active",
			Capabilities: []string{runseat.Capability, runseat.ServeCapability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Serve: true, NoServeHeads: true,
		CapacityCeiling: DefaultCapacityCeiling()}
	action, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)
	action.sharedAccepted.Store(true)
	return action, run, workers
}

func TestReservedWorkerTakesOnlyItsReservationsSeats(t *testing.T) {
	now := time.Now().UTC()
	_, run, _ := reservedWorkers(t, now, map[string]string{"open": "", "reserved": "beamify"})

	offer := gpuOffer("beamify", 1)
	offer.Reservation = "beamify"
	seats, err := run.provisionSeats(offer, now.Add(time.Minute))
	if err != nil || len(seats) != 1 || seats[0].workerID != "worker_reserved" {
		t.Fatalf("the beamify seat: %v %v, want worker_reserved", seats, err)
	}

	_, run, _ = reservedWorkers(t, now, map[string]string{"open": "", "reserved": "beamify"})
	for _, reservation := range []string{"", "other"} {
		offer := gpuOffer("open"+reservation, 1)
		offer.Reservation = reservation
		seats, err := run.provisionSeats(offer, now.Add(time.Minute))
		if reservation == "" && (err != nil || len(seats) != 1 || seats[0].workerID != "worker_open") {
			t.Fatalf("an open seat: %v %v, want worker_open", seats, err)
		}
		if reservation == "other" && err == nil {
			t.Fatalf("a seat serving another reservation went to %v", seats)
		}
	}
}

func TestReservedWorkerFirstThenOpenWorkers(t *testing.T) {
	now := time.Now().UTC()
	_, run, _ := reservedWorkers(t, now, map[string]string{"open": "", "reserved": "beamify"})
	first := serveOffer("first", 8*gib)
	first.Reservation = "beamify"
	seats, err := run.provisionSeats(first, now.Add(time.Minute))
	if err != nil || len(seats) != 1 || seats[0].workerID != "worker_reserved" {
		t.Fatalf("the first beamify serve seat: %v %v, want worker_reserved", seats, err)
	}
	large := serveOffer("large", 128*gib)
	large.Reservation = "beamify"
	seats, err = run.provisionSeats(large, now.Add(time.Minute))
	if err != nil || len(seats) != 1 || seats[0].workerID != "worker_open" {
		t.Fatalf("a beamify seat larger than its reserved Worker: %v %v, want worker_open", seats, err)
	}
	open := serveOffer("open", 8*gib)
	if seats, err = run.provisionSeats(open, now.Add(time.Minute)); err != nil || seats[0].workerID != "worker_open" {
		t.Fatalf("an open serve seat: %v %v, want worker_open", seats, err)
	}
}

func TestCapabilityListsReservedWorkersApart(t *testing.T) {
	now := time.Now().UTC()
	action, _, _ := reservedWorkers(t, now, map[string]string{"open": "", "reserved": "beamify", "spare": "beamify"})
	capability := action.capabilityReport(now)
	if !slices.Contains(capability.Features, actionrun.FeatureRunSeatReserved) {
		t.Fatalf("features %v lack %s", capability.Features, actionrun.FeatureRunSeatReserved)
	}
	summary := capability.Capacity
	if summary.Workers.Available != 1 || summary.Totals.GPUs.Declared != 1 || len(summary.Rooms) != 1 || summary.Rooms[0].WorkerID != "worker_open" {
		t.Fatalf("the summary counts reserved Workers: %+v", summary)
	}
	if len(summary.ReservedRooms) != 2 || summary.ReservedRooms[0].WorkerID != "worker_reserved" ||
		summary.ReservedRooms[1].WorkerID != "worker_spare" {
		t.Fatalf("reserved rooms %+v, want worker_reserved then worker_spare", summary.ReservedRooms)
	}
	for _, room := range summary.ReservedRooms {
		if room.Reservation != "beamify" || room.GPU == nil || room.GPU.Count != 1 || !room.Idle {
			t.Fatalf("reserved room %+v", room)
		}
	}
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("the capability with reserved rooms is refused: %v", err)
	}

	action.mu.Lock()
	action.reservedOff, action.reservedOffAt = true, time.Now()
	action.mu.Unlock()
	capability = action.capabilityReport(now)
	if slices.Contains(capability.Features, actionrun.FeatureRunSeatReserved) || len(capability.Capacity.ReservedRooms) != 0 ||
		capability.Capacity.Workers.Available != 1 {
		t.Fatalf("with run.seat.reserved refused: features %v, summary %+v", capability.Features, capability.Capacity)
	}
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("the capability without run.seat.reserved is refused: %v", err)
	}

	legacy := action.capabilityWith(now, false)
	if len(legacy.Workers) != 1 || legacy.Workers[0].WorkerID != "worker_open" {
		t.Fatalf("the legacy capability lists %+v", legacy.Workers)
	}
}
