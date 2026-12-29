package registry

import (
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRegistryPreservesWorkerIdentityAndAggregatesManifest(t *testing.T) {
	now := time.Now()
	registry, err := New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, workerID := range []string{"existing-worker-1", "existing-worker-2"} {
		if err := registry.Join(orchestratordomain.Membership{
			OrchestratorID: "orchestrator-1", WorkerID: workerID, NodeID: "node-" + workerID,
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	_ = registry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: "existing-worker-1", NodeID: "node-existing-worker-1", Region: "caribbean", Status: "active",
		Capabilities: []string{"transfer.multipart", "relay.http"},
		Total:        workload.Resources{BandwidthMbps: 100}, Available: workload.Resources{BandwidthMbps: 60},
	}, now)
	_ = registry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: "existing-worker-2", NodeID: "node-existing-worker-2", Region: "us-east", Status: "active",
		Capabilities: []string{"transfer.multipart", "action.execute"},
		Total:        workload.Resources{BandwidthMbps: 200}, Available: workload.Resources{BandwidthMbps: 150},
	}, now)
	manifest := registry.Manifest(now, time.Minute, []string{"quic://orchestrator-1.example:7443"})
	if manifest.Total.BandwidthMbps != 300 || manifest.Available.BandwidthMbps != 210 {
		t.Fatalf("unexpected manifest resources: %+v", manifest)
	}
	if len(manifest.Capabilities) != 3 || manifest.Capabilities[0] != "action.execute" {
		t.Fatalf("unexpected capabilities: %v", manifest.Capabilities)
	}
}

type countingStateStore struct{ saves int }

func (s *countingStateStore) Load() (State, error) { return State{}, nil }

func (s *countingStateStore) Save(State) error {
	s.saves++
	return nil
}

func TestRegistrySavesObservationRefreshesAtMostOncePerInterval(t *testing.T) {
	now := time.Now()
	store := &countingStateStore{}
	registry, err := NewWithStore(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1"}, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1", NodeID: "node-1"}, now); err != nil {
		t.Fatal(err)
	}
	saves := store.saves
	observation := orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1", Status: "active"}
	for offset := time.Duration(0); offset < observationSaveInterval; offset += time.Second {
		if err := registry.UpdateObservation(observation, now.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	if store.saves != saves+1 {
		t.Fatalf("saves=%d after heartbeats within one interval, want %d", store.saves, saves+1)
	}
	if current, ok := registry.Observation("worker-1"); !ok || !current.ObservedAt.Equal(now.Add(observationSaveInterval-time.Second)) {
		t.Fatalf("observation=%+v, want the latest heartbeat in memory", current)
	}
	if err := registry.UpdateObservation(observation, now.Add(observationSaveInterval)); err != nil {
		t.Fatal(err)
	}
	if store.saves != saves+2 {
		t.Fatalf("saves=%d after the interval elapsed, want %d", store.saves, saves+2)
	}
}
