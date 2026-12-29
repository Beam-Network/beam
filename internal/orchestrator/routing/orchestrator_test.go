package routing

import (
	"context"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestOrchestratorAuthorizesCircuitAndCommitsLeavesBeforeRoot(t *testing.T) {
	now := time.Now()
	orchestratorRegistry, _ := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	for _, workerID := range []string{"worker-a", "worker-b"} {
		_ = orchestratorRegistry.Join(orchestratordomain.Membership{
			OrchestratorID: "orchestrator", WorkerID: workerID, NodeID: "node-" + workerID, Status: "active",
		}, now)
		_ = orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
			WorkerID: workerID, NodeID: "node-" + workerID, Status: "active",
			Capabilities: []string{"transfer.distribute"}, CircuitEndpoint: workerID + ":9790",
			Available: domain.Resources{CPUMillis: 1000, MemoryBytes: 64 << 20, BandwidthMbps: 1000, Connections: 10, Streams: 10}, ObservedAt: now,
		}, now)
	}
	control := &recordingControl{}
	plan, err := NewOrchestrator(orchestratorRegistry, control).Dispatch(context.Background(), Request{
		TransferID: "transfer", Source: contracts.HTTPEndpoint{URL: "https://source/range"}, Length: 1 << 20,
		SourceAccess: []AccessMetric{
			{WorkerID: "worker-a", RTTMillis: 1, ThroughputMbps: 1000},
			{WorkerID: "worker-b", RTTMillis: 100, ThroughputMbps: 10},
		},
		Destinations: []Destination{{
			DestinationID: "destination", Endpoint: contracts.HTTPEndpoint{URL: "https://destination/upload"},
			Access: []AccessMetric{{WorkerID: "worker-b", RTTMillis: 1, ThroughputMbps: 1000}},
		}},
		Links: []LinkMetric{{FromWorkerID: "worker-a", ToWorkerID: "worker-b", RTTMillis: 1, ThroughputMbps: 1000}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if plan.RootWorkerID != "worker-a" || control.circuit.CircuitID == "" || len(control.offers) != 2 {
		t.Fatalf("plan=%+v control=%+v", plan, control)
	}
	if len(control.commits) != 2 || control.commits[0] != "worker-b" || control.commits[1] != "worker-a" {
		t.Fatalf("commit order=%v", control.commits)
	}
}

type recordingControl struct {
	circuit circuit.Plan
	offers  []domain.Spec
	commits []string
}

func (c *recordingControl) Connected(string) bool { return true }
func (c *recordingControl) UpsertCircuit(_ context.Context, plan circuit.Plan) error {
	c.circuit = plan
	return nil
}
func (c *recordingControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }
func (c *recordingControl) Offer(_ context.Context, _ string, spec domain.Spec) (runtime.Decision, error) {
	c.offers = append(c.offers, spec)
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (c *recordingControl) Commit(_ context.Context, workerID string, _ domain.Commit) error {
	c.commits = append(c.commits, workerID)
	return nil
}
func (c *recordingControl) Cancel(context.Context, string, string, string) error { return nil }
