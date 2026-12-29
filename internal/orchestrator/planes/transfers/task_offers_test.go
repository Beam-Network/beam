package transfers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRoomControlAggregatesWorkerTransferCapability(t *testing.T) {
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orch-1",
		WorkerID: "worker-1", NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: "worker-1", NodeID: "node-1", Status: "active",
		Capabilities: []string{contracts.TransferMultipartCapability},
		Total:        domain.Resources{MemoryBytes: 8 << 20, BandwidthMbps: 2, Connections: 4, Streams: 4},
		Available:    domain.Resources{MemoryBytes: 8 << 20, BandwidthMbps: 2, Connections: 4, Streams: 4},
		ObservedAt:   now,
	}, now); err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch-1", Now: func() time.Time { return now }},
		orchestratorRegistry, fakeWCPControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	control := newTestControl(t, NATSConfig{Hotkey: "hotkey-1", SoftwareVersion: "0.2.0"}, nil, tasks, nil)
	manifest := control.capabilityManifest(now)
	if manifest.ActorType != "orchestrator" || manifest.ActorID != "hotkey-1" ||
		manifest.SoftwareVersion != "0.2.0" || !contracts.SupportsCapability(manifest, contracts.TransferMultipartCapability) {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	for _, protocol := range manifest.Protocols {
		if protocol.Name == contracts.TransferMultipartCapability &&
			(protocol.Min != contracts.TransferMultipartProtocolVersion || protocol.Max != contracts.TransferMultipartProtocolVersion) {
			t.Fatalf("transfer.multipart must advertise exactly protocol v2: %+v", protocol)
		}
	}
	legacy := contracts.NewWorkerCapabilityManifest("worker-legacy", "0.1.0", []string{contracts.TransferMultipartCapability}, 1, 1, now)
	legacy.Protocols = []contracts.ProtocolRange{{Name: contracts.TransferMultipartCapability, Min: 1, Max: 1}}
	if contracts.SupportsCapability(legacy, contracts.TransferMultipartCapability) {
		t.Fatal("transfer.multipart v1 manifests must not be schedulable")
	}
}

func TestTaskOfferBatchCancelIsBatchScopedAndFencesLateOffers(t *testing.T) {
	now := time.Now().UTC()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orch-1",
		WorkerID: "worker-1", NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{
		WorkerID: "worker-1", NodeID: "node-1", Status: "active",
		Capabilities: []string{contracts.TransferMultipartCapability},
		Total:        domain.Resources{MemoryBytes: 64 << 20, BandwidthMbps: 8, Connections: 8, Streams: 8},
		Available:    domain.Resources{MemoryBytes: 64 << 20, BandwidthMbps: 8, Connections: 8, Streams: 8},
		ObservedAt:   now,
	}, now); err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch-1"},
		orchestratorRegistry, fakeWCPControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	control := newTestControl(t, NATSConfig{Environment: "dev", Hotkey: "hotkey-1"}, nil, tasks, nil)
	offerBatch := func(batchID, offerID string) []byte {
		return beamCorePayload(t, map[string]any{
			"type": "task_offer_batch", "batch_id": batchID, "transfer_id": "transfer-" + batchID, "assignment_timeout_ms": 30_000,
			"offers": []map[string]any{{
				"offer_id": offerID,
				"source": map[string]any{"url": "https://source.invalid/object", "chunk_size": 8,
					"headers": map[string]string{"Range": "bytes=0-7"}},
				"destinations": []map[string]any{{"url": "https://bucket.invalid/part?X-Amz-Signature=sig"}},
			}},
		})
	}
	cancel := func(batchIDs ...string) error {
		return control.handleTaskOfferBatchCancel(context.Background(), beamCorePayload(t,
			map[string]any{"type": "task_offer_batch_cancel", "batch_ids": batchIDs}))
	}

	if err := control.handleTaskOfferBatch(context.Background(), offerBatch("batch-live", "offer-live")); err != nil {
		t.Fatalf("v2 offer was rejected: %v", err)
	}
	live, ok := tasks.Record("offer-live/offer-live")
	if !ok || live.BatchID != "batch-live" || live.TransferID != "transfer-batch-live" || !live.Spec.Lease.OfferExpiresAt.After(now.Add(29*time.Second)) {
		t.Fatalf("dispatch record must keep its BeamCore batch, transfer and batch deadline: %+v", live)
	}

	if err := cancel("batch-live", "batch-late"); err != nil {
		t.Fatal(err)
	}
	if live, _ = tasks.Record("offer-live/offer-live"); live.State != dispatch.StateCancelled {
		t.Fatalf("cancelled batch workload state=%s, want cancelled", live.State)
	}
	if err := control.handleTaskOfferBatch(context.Background(), offerBatch("batch-late", "offer-late")); err == nil {
		t.Fatal("offer of a batch cancelled before arrival was dispatched")
	}
	if _, ok := tasks.Record("offer-late/offer-late"); ok {
		t.Fatal("tombstoned batch created a dispatch record")
	}
	if err := control.handleTaskOfferBatch(context.Background(), offerBatch("batch-other", "offer-other")); err != nil {
		t.Fatalf("unrelated batch was fenced: %v", err)
	}
	if err := cancel(); err == nil {
		t.Fatal("cancel without batch ids was accepted")
	}
	if err := cancel(" "); err == nil {
		t.Fatal("cancel with a blank batch id was accepted")
	}
	mistyped := beamCorePayload(t, map[string]any{"type": "task_offer_batch_cancel", "batch_id": "batch-x", "offers": []any{}})
	if err := control.handleTaskOfferBatch(context.Background(), mistyped); err == nil {
		t.Fatal("payload whose type differs from its subject was accepted")
	}
}

func TestTaskOfferResultRetryAcknowledgementKeepsTheResult(t *testing.T) {
	connection := &sessiontest.FakeConn{Reply: func(string) map[string]any {
		return map[string]any{"type": "task_offer_result_ack", "offer_id": "offer-1", "status": "retry", "reason": "storage_evidence_pending"}
	}}
	control := newTestControl(t, NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "http://gateway.test"}, connection,
		&dispatch.Service{}, nil)
	record := scalarRecord(t)
	result := domain.Result{State: domain.StateCompleted, Outputs: map[string]string{"part.7.sha256": "expected-hash"}}
	err := control.DeliverResult(context.Background(), record, result)
	var terminal *dispatch.TerminalDeliveryError
	if err == nil || errors.As(err, &terminal) {
		t.Fatalf("retry acknowledgement must keep the result for resending: %v", err)
	}
	requests := connection.Requests()
	if len(requests) != 1 || requests[0].Subject != "beam.orch.control.v2.dev.orch.hotkey-1.task_offer_result" {
		t.Fatalf("task_offer_result requests %+v", requests)
	}
	connection.Reply = func(string) map[string]any {
		return map[string]any{"type": "task_offer_result_ack", "offer_id": "offer-1", "status": "accepted"}
	}
	if err := control.DeliverResult(context.Background(), record, result); err != nil {
		t.Fatalf("accepted result: %v", err)
	}
	control.control.Store(nil)
	if err := control.DeliverResult(context.Background(), record, result); err == nil {
		t.Fatal("a result was delivered without a session")
	}
}
