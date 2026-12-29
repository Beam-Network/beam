package routing

import (
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestPlannerBuildsFasterMultiHopDistributionTree(t *testing.T) {
	now := time.Now()
	orchestratorRegistry, _ := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	for _, workerID := range []string{"worker-a", "worker-b", "worker-c"} {
		_ = orchestratorRegistry.Join(orchestratordomain.Membership{
			OrchestratorID: "orchestrator", WorkerID: workerID, NodeID: "node-" + workerID, Status: "active",
		}, now)
		_ = orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
			WorkerID: workerID, NodeID: "node-" + workerID, Status: "active", Region: workerID,
			Capabilities: []string{"transfer.distribute"}, CircuitEndpoint: workerID + ":9790",
			Available: domain.Resources{CPUMillis: 1000, MemoryBytes: 64 << 20, BandwidthMbps: 1000, Connections: 10, Streams: 10}, ObservedAt: now,
		}, now)
	}
	length := int64(100 << 20)
	plan, err := New(orchestratorRegistry, func(string) bool { return true }).Build(Request{
		TransferID: "transfer-1", Source: contracts.HTTPEndpoint{URL: "https://source/range"}, Length: length,
		SourceAccess: []AccessMetric{
			{WorkerID: "worker-a", RTTMillis: 1, ThroughputMbps: 1000},
			{WorkerID: "worker-b", RTTMillis: 500, ThroughputMbps: 10},
			{WorkerID: "worker-c", RTTMillis: 500, ThroughputMbps: 10},
		},
		Destinations: []Destination{{
			DestinationID: "destination-1", Endpoint: contracts.HTTPEndpoint{URL: "https://destination/upload"},
			Access: []AccessMetric{{WorkerID: "worker-c", RTTMillis: 1, ThroughputMbps: 1000}},
		}},
		Links: []LinkMetric{
			{FromWorkerID: "worker-a", ToWorkerID: "worker-b", RTTMillis: 1, ThroughputMbps: 1000},
			{FromWorkerID: "worker-b", ToWorkerID: "worker-c", RTTMillis: 1, ThroughputMbps: 1000},
			{FromWorkerID: "worker-a", ToWorkerID: "worker-c", RTTMillis: 1, ThroughputMbps: 10},
		},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if plan.RootWorkerID != "worker-a" || len(plan.Nodes) != 3 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	nodes := make(map[string]Node)
	for _, node := range plan.Nodes {
		nodes[node.WorkerID] = node
	}
	if nodes["worker-b"].ParentWorkerID != "worker-a" || nodes["worker-c"].ParentWorkerID != "worker-b" {
		t.Fatalf("expected a->b->c tree, got %+v", plan.Nodes)
	}
	if len(nodes["worker-c"].Destinations) != 1 {
		t.Fatalf("destination not assigned to c: %+v", nodes["worker-c"])
	}
}
