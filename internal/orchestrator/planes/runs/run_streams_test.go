//go:build unix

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
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func streamWorkers(t *testing.T, now time.Time, capabilities map[string][]string) *registry.Registry {
	t.Helper()
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for id, listed := range capabilities {
		if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: "node_" + id, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		capacity := domain.Resources{CPUMillis: 4000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30}
		if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: "node_" + id, Status: "active", Capabilities: listed,
			Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	return workers
}

func TestCapabilityAdvertisesRunStreams(t *testing.T) {
	now := time.Now().UTC()
	workers := streamWorkers(t, now, map[string][]string{"lanes": {runseat.Capability, runseat.StreamsCapability}, "seats": {runseat.Capability}})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}}, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	a.AttachRunConnector(&RunConnector{})
	capability := a.capability(now)
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("capability contract: %v", err)
	}
	if !slices.Contains(capability.Features, actionrun.WorkerFeatureRunStreams) || !slices.Contains(capability.Features, runseat.Capability) {
		t.Fatalf("features: %v", capability.Features)
	}
	features := map[string][]string{}
	for _, worker := range capability.Workers {
		features[worker.WorkerID] = worker.Features
	}
	if !slices.Equal(features["lanes"], []string{actionrun.WorkerFeatureRunSeat, actionrun.WorkerFeatureRunStreams}) ||
		!slices.Equal(features["seats"], []string{actionrun.WorkerFeatureRunSeat}) {
		t.Fatalf("worker features: %v", features)
	}
}

func TestLaneOfferPlacedOnStreamWorkers(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	offer := func(streams bool) *runcontrol.SeatOffer {
		value := &runcontrol.SeatOffer{RunID: "drun_place", OfferID: "offer_place", GroupID: "group_place", Role: "stage", Lifetime: "session",
			Runtime: "oci", TrustLevel: "verified", Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 1 << 20, ScratchBytes: 1 << 20},
			Seats: []runcontrol.OfferSeat{{SeatID: "seat_0", ExecutionID: "exe_0", AttemptID: "att_0", Attempt: 1}}}
		if streams {
			value.Streams = &runcontrol.SeatOfferStreams{EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k"},
				Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage"}}}
		}
		return value
	}
	for _, check := range []struct {
		workers map[string][]string
		streams bool
		want    string
	}{
		{map[string][]string{"seats": {runseat.Capability}, "lanes": {runseat.Capability, runseat.StreamsCapability}}, true, "lanes"},
		{map[string][]string{"seats": {runseat.Capability}}, true, ""},
		{map[string][]string{"seats": {runseat.Capability}}, false, "seats"},
	} {
		workers := streamWorkers(t, now, check.workers)
		tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
			tasks, workers, gateCircuits{}, runKey)
		if err != nil {
			t.Fatal(err)
		}
		seats, err := run.provisionSeats(offer(check.streams), now.Add(time.Minute))
		if check.want == "" {
			if err == nil {
				t.Fatalf("a lane offer is placed on %s, which does not list run.streams", seats[0].workerID)
			}
			continue
		}
		if err != nil || len(seats) != 1 || seats[0].workerID != check.want || (seats[0].offerStreams != nil) != check.streams {
			t.Fatalf("placed %+v: %v", seats, err)
		}
	}
}
