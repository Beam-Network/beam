package transfers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type failingOfferControl struct {
	fakeWCPControl
	fail map[string]bool
}

func (c failingOfferControl) Offer(_ context.Context, _ string, spec domain.Spec) (workloadruntime.Decision, error) {
	if c.fail[spec.AttemptID] {
		return workloadruntime.Decision{}, errors.New("worker refused the offer")
	}
	return workloadruntime.Decision{Accepted: true}, nil
}

func TestTaskOfferBatchDispatchesRemainingOffersAfterAFailure(t *testing.T) {
	now := time.Now().UTC()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orch-1",
		WorkerID: "worker-1", NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	resources := domain.Resources{MemoryBytes: 64 << 20, BandwidthMbps: 8, Connections: 8, Streams: 8}
	if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: "worker-1", NodeID: "node-1", Status: "active",
		Capabilities: []string{contracts.TransferMultipartCapability},
		Total:        resources, Available: resources, ObservedAt: now,
	}, now); err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch-1"}, orchestratorRegistry,
		failingOfferControl{fail: map[string]bool{"offer-bad": true}}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	control := newTestControl(t, NATSConfig{Environment: "dev", Hotkey: "hotkey-1"}, nil, tasks, nil)
	offer := func(offerID string) map[string]any {
		return map[string]any{
			"offer_id": offerID,
			"source": map[string]any{"url": "https://source.invalid/object", "chunk_size": 8,
				"headers": map[string]string{"Range": "bytes=0-7"}},
			"destinations": []map[string]any{{"url": "https://bucket.invalid/part?X-Amz-Signature=sig"}},
		}
	}
	batch := beamCorePayload(t, map[string]any{
		"type": "task_offer_batch", "batch_id": "batch-1", "assignment_timeout_ms": 30_000,
		"offers": []map[string]any{offer("offer-bad"), offer("offer-good")},
	})
	if err := control.handleTaskOfferBatch(context.Background(), batch); err == nil {
		t.Fatal("the failed offer was not reported")
	}
	if record, ok := tasks.Record("offer-good/offer-good"); !ok || record.State == dispatch.StateReceived {
		t.Fatalf("the offer after the failure was not dispatched: %+v", record)
	}
}

func TestTaskOfferBatchCommitsUntilTheCoreDeadline(t *testing.T) {
	control, tasks := authenticatedControl(t, []string{contracts.TransferMultipartCapability}, 64<<20)
	batch := beamCorePayload(t, map[string]any{
		"type": "task_offer_batch", "batch_id": "batch-deadline", "assignment_timeout_ms": 30_000,
		"offers": []map[string]any{{
			"offer_id": "offer-deadline",
			"source": map[string]any{"url": "https://source.invalid/object", "chunk_size": 8,
				"headers": map[string]string{"Range": "bytes=0-7"}},
			"destinations": []map[string]any{{"url": "https://bucket.invalid/part?X-Amz-Signature=sig"}},
		}},
	})
	before := time.Now()
	if err := control.handleTaskOfferBatch(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	record, ok := tasks.Record("offer-deadline/offer-deadline")
	if !ok || record.State != dispatch.StateCommitted {
		t.Fatalf("the offer was not committed: %+v", record)
	}
	if record.AssignmentExpiresAt.Before(before.Add(30*time.Second)) || record.AssignmentExpiresAt.After(after.Add(30*time.Second)) {
		t.Fatalf("assignment expires at %s, want the Core deadline 30s after receipt", record.AssignmentExpiresAt)
	}
}
