package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"slices"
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

func spreadConnector(t *testing.T, now time.Time, workers int, shared bool) *RunConnector {
	t.Helper()
	members, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	capacity := domain.Resources{CPUMillis: 8000, MemoryBytes: 8 * gib, ScratchBytes: 16 * gib}
	for index := 1; index <= workers; index++ {
		workerID, nodeID := fmt.Sprintf("worker_%d", index), fmt.Sprintf("node_%d", index)
		if err := members.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: workerID, NodeID: nodeID, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		if err := members.UpdateObservation(orchestrator.WorkerObservation{WorkerID: workerID, NodeID: nodeID, Status: "active",
			Capabilities: []string{runseat.Capability, runseat.ServeCapability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, members, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Serve: true, NoServeHeads: true, CapacityCeiling: DefaultCapacityCeiling()}
	action, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, members)
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, members, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)
	action.sharedAccepted.Store(shared)
	return run
}

func spreadOffer(run, offer, key string) *runcontrol.SeatOffer {
	value := serveOffer(run, gib)
	value.OfferID, value.GroupID = "offer_"+offer, "group_"+offer
	value.Seats[0].SeatID, value.Seats[0].ExecutionID, value.Seats[0].AttemptID = "s-"+offer, "x-s-"+offer, "s-"+offer+"-a1"
	value.SpreadKey = key
	return value
}

func placeReplicas(t *testing.T, run *RunConnector, now time.Time, offers ...[3]string) []string {
	t.Helper()
	workers := make([]string, 0, len(offers))
	for _, entry := range offers {
		seats, err := run.provisionSeats(spreadOffer(entry[0], entry[1], entry[2]), now.Add(time.Minute))
		if err != nil || len(seats) != 1 {
			t.Fatalf("offer %s: %v %v", entry[1], seats, err)
		}
		workers = append(workers, seats[0].workerID)
	}
	return workers
}

func distinct(workers []string) int {
	seen := map[string]bool{}
	for _, worker := range workers {
		seen[worker] = true
	}
	return len(seen)
}

func TestSpreadKeyPutsReplicasOnDistinctWorkers(t *testing.T) {
	now := time.Now().UTC()
	packed := placeReplicas(t, spreadConnector(t, now, 3, true), now, [3]string{"a", "a", ""}, [3]string{"b", "b", ""}, [3]string{"c", "c", ""})
	if distinct(packed) != 1 {
		t.Fatalf("without a key, best fit spread the replicas over %v", packed)
	}
	spread := placeReplicas(t, spreadConnector(t, now, 3, true), now, [3]string{"a", "a", "dep_x"}, [3]string{"b", "b", "dep_x"}, [3]string{"c", "c", "dep_x"})
	if distinct(spread) != 3 {
		t.Fatalf("with one key, the replicas went to %v", spread)
	}

	run := spreadConnector(t, now, 2, true)
	placeReplicas(t, run, now, [3]string{"a", "a", "dep_x"})
	for _, seat := range run.seats {
		if seat.spreadKey != "dep_x" {
			t.Fatalf("seat %s keeps key %q", seat.seatID, seat.spreadKey)
		}
	}
}

func TestSpreadKeyFallsBackToBestFit(t *testing.T) {
	now := time.Now().UTC()
	one := placeReplicas(t, spreadConnector(t, now, 1, true), now, [3]string{"a", "a", "dep_x"}, [3]string{"b", "b", "dep_x"}, [3]string{"c", "c", "dep_x"})
	if distinct(one) != 1 || one[0] != "worker_1" {
		t.Fatalf("one Worker: %v", one)
	}
	two := placeReplicas(t, spreadConnector(t, now, 2, true), now, [3]string{"a", "a", "dep_x"}, [3]string{"b", "b", "dep_x"}, [3]string{"c", "c", "dep_x"})
	if two[0] == two[1] || distinct(two) != 2 {
		t.Fatalf("two Workers: %v", two)
	}

	run := spreadConnector(t, now, 2, true)
	placed := placeReplicas(t, run, now, [3]string{"a", "a", ""}, [3]string{"b", "b", ""}, [3]string{"c", "c", ""}, [3]string{"d", "d", "dep_x"})
	if placed[3] == placed[0] {
		t.Fatalf("a seat went to the full Worker %s: %v", placed[0], placed)
	}
}

func TestSpreadKeyAvoidsOnlyOtherRunsWithTheKey(t *testing.T) {
	now := time.Now().UTC()
	for _, offers := range [][][3]string{
		{{"a", "a", "dep_x"}, {"b", "b", "dep_y"}, {"a", "a2", "dep_x"}},
		{{"a", "a", "dep_x"}, {"c", "c", ""}},
	} {
		if placed := placeReplicas(t, spreadConnector(t, now, 2, true), now, offers...); distinct(placed) != 1 {
			t.Fatalf("seats of another key, without one or of the same run were spread: %v", placed)
		}
	}
}

func TestSpreadKeyWithoutSharedWorkers(t *testing.T) {
	now := time.Now().UTC()
	run := spreadConnector(t, now, 2, false)
	placed := placeReplicas(t, run, now, [3]string{"a", "a", "dep_x"}, [3]string{"b", "b", "dep_x"})
	if distinct(placed) != 2 {
		t.Fatalf("seats alone: %v", placed)
	}
	if _, err := run.provisionSeats(spreadOffer("c", "c", "dep_x"), now.Add(time.Minute)); err == nil {
		t.Fatal("a third seat shared a Worker without shared seats")
	}
}

func TestCapabilityAdvertisesRunSeatSpread(t *testing.T) {
	now := time.Now().UTC()
	a, _ := serveConnectors(t, now, DefaultCapacityCeiling())
	for _, capability := range []actionrun.ActionCapability{a.capabilityReport(now), a.capability(now)} {
		if !slices.Contains(capability.Features, actionrun.FeatureRunSeatSpread) || !slices.Contains(capability.Features, actionrun.WorkerFeatureRunSeat) {
			t.Fatalf("features: %v", capability.Features)
		}
		if _, err := actionrun.Encode(capability); err != nil {
			t.Fatalf("the capability with run.seat.spread does not encode: %v", err)
		}
	}
	a.mu.Lock()
	a.spreadOff, a.spreadOffAt = true, time.Now()
	a.mu.Unlock()
	if features := a.capabilityReport(now).Features; slices.Contains(features, actionrun.FeatureRunSeatSpread) || !slices.Contains(features, actionrun.FeatureRunSeatShared) {
		t.Fatalf("features after AR refused run.seat.spread: %v", features)
	}
	a.mu.Lock()
	a.spreadOffAt = time.Now().Add(-legacyRetry)
	a.mu.Unlock()
	if !slices.Contains(a.capabilityReport(now).Features, actionrun.FeatureRunSeatSpread) {
		t.Fatal("run.seat.spread not tried again after legacyRetry")
	}
}
