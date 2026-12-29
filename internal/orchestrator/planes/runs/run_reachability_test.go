package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/reachability"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func reachabilityConnectors(t *testing.T, now time.Time) (*ActionConnector, *RunConnector) {
	t.Helper()
	a, run := serveConnectors(t, now, DefaultCapacityCeiling())
	capacity := domain.Resources{CPUMillis: 2000, MemoryBytes: 2 * gib, ScratchBytes: 4 * gib}
	for _, worker := range []struct{ id, endpoint string }{{"worker_vps", "203.0.113.10:7443"}, {"worker_closed", "198.51.100.7:7443"}} {
		public, _, _ := ed25519.GenerateKey(rand.Reader)
		nodeID := runcontrol.CircuitNodeID(public)
		if err := run.registry.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: worker.id, NodeID: nodeID, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		if err := run.registry.UpdateObservation(orchestrator.WorkerObservation{WorkerID: worker.id, NodeID: nodeID, NodePublicKey: public,
			Status: "active", Capabilities: []string{runseat.Capability, runseat.ServeCapability}, Total: capacity, Available: capacity,
			ObservedAt: now, CircuitEndpoint: worker.endpoint}, now); err != nil {
			t.Fatal(err)
		}
	}
	prober := reachability.NewProber(run.registry.Observations, func(_ context.Context, endpoint, _ string) error {
		if endpoint == "203.0.113.10:7443" {
			return nil
		}
		return errors.New("connection refused")
	}, 0, 0)
	prober.Sweep(context.Background())
	prober.Wait()
	run.AttachReachability(prober)
	return a, run
}

func TestCapabilityReportsVerifiedReachabilityClasses(t *testing.T) {
	now := time.Now()
	a, _ := reachabilityConnectors(t, now)

	capability := a.capabilityReport(now)
	summary := capability.Capacity
	if summary.Reachability == nil || *summary.Reachability != (actionrun.CapacityReachability{Direct: 1, RelayOnly: 2}) {
		t.Fatalf("reachability counts: %+v", summary.Reachability)
	}
	classes := map[string]string{}
	for _, room := range summary.Rooms {
		classes[room.WorkerID] = room.Reachability
	}
	want := map[string]string{"worker_5": actionrun.ReachabilityRelayOnly, "worker_vps": actionrun.ReachabilityDirect,
		"worker_closed": actionrun.ReachabilityRelayOnly}
	for worker, class := range want {
		if classes[worker] != class {
			t.Fatalf("room %s: %q, want %q (rooms %v)", worker, classes[worker], class, classes)
		}
	}
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("the capability with classes does not encode: %v", err)
	}

	a.policy.CapacityReport = CapacityReportWorkers
	legacy := a.capabilityReport(now)
	for _, worker := range legacy.Workers {
		if worker.Reachability != want[worker.WorkerID] {
			t.Fatalf("worker %s: %q, want %q", worker.WorkerID, worker.Reachability, want[worker.WorkerID])
		}
	}
	if _, err := actionrun.Encode(legacy); err != nil {
		t.Fatalf("the per-Worker capability with classes does not encode: %v", err)
	}
	a.policy.CapacityReport = ""

	a.setReachabilityOff()
	if capability := a.capabilityReport(now); carriesReachability(capability) {
		t.Fatalf("classes after AR refused them: %+v", capability.Capacity.Reachability)
	}
	a.mu.Lock()
	a.reachabilityOffAt = time.Now().Add(-legacyRetry)
	a.mu.Unlock()
	if capability := a.capabilityReport(now); !carriesReachability(capability) {
		t.Fatal("classes not tried again after legacyRetry")
	}
}

func TestSeatProvisionedCarriesClassesOnceAccepted(t *testing.T) {
	now := time.Now()
	a, run := reachabilityConnectors(t, now)
	offer := serveOffer("reach", gib)
	seats := []*runSeat{}
	for index, worker := range []string{"worker_5", "worker_vps", "worker_closed"} {
		seats = append(seats, &runSeat{runID: offer.RunID, seatID: "s" + string(rune('0'+index)), attemptID: "a" + string(rune('0'+index)), workerID: worker})
	}

	for _, seat := range run.seatProvisioned(offer, seats).Seats {
		if seat.Reachability != "" {
			t.Fatalf("seat %s carries %q before AR accepted classes", seat.SeatID, seat.Reachability)
		}
	}

	a.reachabilityAccepted.Store(true)
	provisioned := run.seatProvisioned(offer, seats)
	want := []string{actionrun.ReachabilityRelayOnly, actionrun.ReachabilityDirect, actionrun.ReachabilityRelayOnly}
	for index, seat := range provisioned.Seats {
		if seat.Reachability != want[index] {
			t.Fatalf("seat on %s: %q, want %q", seat.WorkerID, seat.Reachability, want[index])
		}
	}

	if provisioned.Seats[2].Circuit == nil || provisioned.Seats[0].Circuit != nil {
		t.Fatalf("circuits: %+v", provisioned.Seats)
	}
	if _, err := runcontrol.Encode(provisioned); err != nil {
		t.Fatalf("seat_provisioned with classes does not encode: %v", err)
	}
}

func TestEmptySummaryCarriesZeroClassCounts(t *testing.T) {
	now := time.Now()
	a, _ := reachabilityConnectors(t, now)
	later := now.Add(time.Hour)
	capability := a.capabilityReportWith(later, true)
	if capability.Capacity.Workers.Available != 0 || capability.Capacity.Reachability == nil ||
		*capability.Capacity.Reachability != (actionrun.CapacityReachability{}) {
		t.Fatalf("summary: workers %+v, reachability %+v", capability.Capacity.Workers, capability.Capacity.Reachability)
	}
	if !carriesReachability(capability) {
		t.Fatal("an empty summary with classes on does not carry them")
	}
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("empty summary with zero counts does not encode: %v", err)
	}
	if capability := a.capabilityReportWith(later, false); capability.Capacity.Reachability != nil {
		t.Fatal("counts without classes")
	}
}

func TestSeatProvisionedOneClassPerWorker(t *testing.T) {
	now := time.Now()
	a, run := reachabilityConnectors(t, now)
	a.reachabilityAccepted.Store(true)
	offer := serveOffer("reach2", gib)
	seats := []*runSeat{
		{runID: offer.RunID, seatID: "s0", attemptID: "a0", workerID: "worker_vps"},
		{runID: offer.RunID, seatID: "s1", attemptID: "a1", workerID: "worker_vps"},
		{runID: offer.RunID, seatID: "s2", attemptID: "a2", workerID: "worker_gone"},
	}
	provisioned := run.seatProvisioned(offer, seats)
	want := []string{actionrun.ReachabilityDirect, actionrun.ReachabilityDirect, actionrun.ReachabilityRelayOnly}
	for index, seat := range provisioned.Seats {
		if seat.Reachability != want[index] {
			t.Fatalf("seat %s on %s: %q, want %q", seat.SeatID, seat.WorkerID, seat.Reachability, want[index])
		}
	}
	if provisioned.Seats[2].Circuit != nil || provisioned.Seats[0].Circuit == nil || *provisioned.Seats[0].Circuit != *provisioned.Seats[1].Circuit {
		t.Fatalf("circuits: %+v", provisioned.Seats)
	}
	if _, err := runcontrol.Encode(provisioned); err != nil {
		t.Fatalf("does not encode: %v", err)
	}
}
