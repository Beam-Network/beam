package scheduling

import (
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func TestSchedulerSelectsCompatibleWorkerWithMostCapacity(t *testing.T) {
	now := time.Now()
	orchestratorRegistry, _ := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	for _, candidate := range []struct {
		workerID     string
		bandwidth    int64
		capabilities []string
	}{
		{"worker-a", 100, []string{"transfer.multipart"}},
		{"worker-b", 300, []string{"transfer.multipart", "relay.http"}},
		{"worker-c", 900, []string{"relay.http"}},
	} {
		_ = orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID}, now)
		_ = orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
			WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID,
			Status: "active", Capabilities: candidate.capabilities,
			Available: workload.Resources{BandwidthMbps: candidate.bandwidth}, ObservedAt: now,
		}, now)
	}
	placement, err := New(orchestratorRegistry).Select(Request{
		RequiredCapabilities: []string{"transfer.multipart"},
		Resources:            workload.Resources{BandwidthMbps: 50},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if placement.WorkerID != "worker-b" {
		t.Fatalf("selected %s, want worker-b", placement.WorkerID)
	}
}

func TestSchedulerPrefersWorkersInTheRequestedRegions(t *testing.T) {
	now := time.Now()
	orchestratorRegistry, _ := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	for _, candidate := range []struct {
		workerID, region string
		bandwidth        int64
		capabilities     []string
	}{
		{"worker-far", "apac", 900, []string{"room.net"}},
		{"worker-alice", "weur", 300, []string{"room.net"}},
		{"worker-bob", "enam", 400, []string{"room.net"}},
		{"worker-both", "weur", 100, []string{"room.stream"}},
	} {
		_ = orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID}, now)
		_ = orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
			WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID, Region: candidate.region,
			Status: "active", Capabilities: candidate.capabilities,
			Available: workload.Resources{BandwidthMbps: candidate.bandwidth}, ObservedAt: now,
		}, now)
	}
	scheduler := New(orchestratorRegistry)
	for _, test := range []struct {
		regions []string
		want    string
	}{
		{nil, "worker-far"},
		{[]string{"weur", "enam"}, "worker-bob"},
		{[]string{"weur", "weur"}, "worker-alice"},
		{[]string{"weur", "sam"}, "worker-alice"},
		{[]string{"oc", "afr"}, "worker-far"},
	} {
		placement, err := scheduler.Select(Request{RequiredCapabilities: []string{"room.net"}, PreferredRegions: test.regions}, now)
		if err != nil {
			t.Fatal(err)
		}
		if placement.WorkerID != test.want {
			t.Errorf("regions %v: selected %s, want %s", test.regions, placement.WorkerID, test.want)
		}
	}
}

func TestSchedulerNearnessUsesBroadRegionClaims(t *testing.T) {
	now := time.Now()
	weur := "weur"
	orchestratorRegistry, _ := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	for _, candidate := range []struct {
		workerID, region string
		claim            *string
		bandwidth        int64
	}{
		{"worker-nyc3", "nyc3", nil, 900},
		{"worker-fra1-media", "fra1", &weur, 100},
		{"worker-enam-label", "enam", nil, 200},
	} {
		observation := orchestratordomain.WorkerObservation{
			WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID, Region: candidate.region,
			Status: "active", Capabilities: []string{"room.net"},
			Available: workload.Resources{BandwidthMbps: candidate.bandwidth}, ObservedAt: now,
		}
		if candidate.claim != nil {
			observation.Media = &mediacontracts.WorkerCapacity{WorkerID: candidate.workerID, RegionClaim: candidate.claim}
		}
		_ = orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: candidate.workerID, NodeID: "node-" + candidate.workerID}, now)
		_ = orchestratorRegistry.UpdateObservation(observation, now)
	}
	scheduler := New(orchestratorRegistry)
	for _, test := range []struct {
		regions []string
		want    string
	}{
		{[]string{"weur", "weur"}, "worker-fra1-media"},
		{[]string{"enam", "sam"}, "worker-enam-label"},
		{[]string{"weur", "enam"}, "worker-enam-label"},
		{[]string{"apac", "oc"}, "worker-nyc3"},
	} {
		placement, err := scheduler.Select(Request{RequiredCapabilities: []string{"room.net"}, PreferredRegions: test.regions}, now)
		if err != nil {
			t.Fatal(err)
		}
		if placement.WorkerID != test.want {
			t.Errorf("regions %v: selected %s, want %s", test.regions, placement.WorkerID, test.want)
		}
	}
	for _, test := range []struct {
		observation orchestratordomain.WorkerObservation
		want        string
	}{
		{orchestratordomain.WorkerObservation{Region: "nyc3"}, ""},
		{orchestratordomain.WorkerObservation{Region: "eeur"}, "eeur"},
		{orchestratordomain.WorkerObservation{Region: "enam", Media: &mediacontracts.WorkerCapacity{RegionClaim: &weur}}, "weur"},
		{orchestratordomain.WorkerObservation{Region: "sfo3", Media: &mediacontracts.WorkerCapacity{}}, ""},
	} {
		if got := BroadRegion(test.observation); got != test.want {
			t.Errorf("BroadRegion(%q) = %q, want %q", test.observation.Region, got, test.want)
		}
	}
}
