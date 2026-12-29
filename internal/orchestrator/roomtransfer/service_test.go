package roomtransfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestServiceReusesWorkerAcrossCompactLanesAndRedeemsConcurrently(t *testing.T) {
	now := time.Now().UTC()
	control := &testControl{}
	dispatcher := testDispatcher(t, now, control)
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	provisioner := newTestProvisioner(t, now)
	service.RegisterProvisioner(provisioner)
	service.RegisterSink(&testRoomSink{})
	batch := testBatch(t, now)
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, ok := store.Get(batch.BatchID)
	if !ok || len(record.Lanes) != 2 || control.count() != 2 || provisioner.count() != 4 {
		t.Fatalf("record=%+v offers=%d provisions=%d", record, control.count(), provisioner.count())
	}
	for _, lane := range record.Lanes {
		if lane.State != LaneDispatched || lane.WorkerID != "worker-1" || len(lane.TargetLeases) != 1 || lane.SourceLease == nil {
			t.Fatalf("unexpected lane: %+v", lane)
		}
	}
	if provisioner.maxConcurrent < 2 {
		t.Fatalf("lease redemption was sequential: max_concurrent=%d", provisioner.maxConcurrent)
	}
}

func TestReplayResumesAfterProvisionerReconnects(t *testing.T) {
	now := time.Now().UTC()
	control := &testControl{}
	dispatcher := testDispatcher(t, now, control)
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	batch := testBatch(t, now)
	batch.Lanes = batch.Lanes[:1]
	if err := service.Submit(context.Background(), batch); err == nil {
		t.Fatal("expected unavailable tunnel provisioner")
	}
	record, ok := store.Get(batch.BatchID)
	if !ok || record.Lanes[batch.Lanes[0].LaneID].WorkerID != "worker-1" {
		t.Fatalf("pending lane was not durably placed: %+v", record)
	}
	provisioner := newTestProvisioner(t, now)
	service.RegisterProvisioner(provisioner)
	service.Replay(context.Background())
	record, _ = store.Get(batch.BatchID)
	if record.Lanes[batch.Lanes[0].LaneID].State != LaneDispatched || control.count() != 1 || provisioner.count() != 2 {
		t.Fatalf("replay failed: record=%+v offers=%d provisions=%d", record, control.count(), provisioner.count())
	}
}

func TestServiceCancelsEveryActiveLaneForTransfer(t *testing.T) {
	now := time.Now().UTC()
	control := &testControl{}
	dispatcher := testDispatcher(t, now, control)
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	service.RegisterSink(&testRoomSink{})
	batch := testBatch(t, now)
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	if err := service.Cancel(context.Background(), contracts.RoomTaskCancel{Type: "room_task_cancel",
		SchemaVersion: contracts.RoomTransferSchemaVersion, TransferID: batch.TransferID,
		Reason: "source_cancelled", CancelledAt: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	if control.cancelCount() != 2 {
		t.Fatalf("cancelled workloads = %d, want 2", control.cancelCount())
	}
	for _, lane := range record.Lanes {
		if lane.State != LaneCancelled || lane.Error != "source_cancelled" {
			t.Fatalf("cancelled lane = %+v", lane)
		}
	}
}

func TestScopedCancellationPreservesOtherAttempts(t *testing.T) {
	for _, schema := range []string{contracts.RoomTransferSchemaVersion, contracts.RoomStorageSchemaVersion} {
		t.Run(schema, func(t *testing.T) {
			now := time.Now().UTC()
			store := NewMemoryStore()
			service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range []string{"old", "recovery"} {
				batch := testBatch(t, now)
				batch.BatchID, batch.SchemaVersion = id, schema
				batch.Lanes[0].Attempt = int64(i + 1)
				if err := store.Put(Record{Batch: batch, Lanes: map[string]LaneRecord{
					"lane-a": {LaneID: "lane-a", State: LanePending},
					"lane-b": {LaneID: "lane-b", State: LanePending},
				}}); err != nil {
					t.Fatal(err)
				}
			}
			request := contracts.RoomTaskCancel{Type: "room_task_cancel", SchemaVersion: schema,
				TransferID: "transfer-1", LaneID: "lane-a", Attempt: 1, Reason: "attempt_expired", CancelledAt: now}
			if err := service.Cancel(context.Background(), request); err != nil {
				t.Fatal(err)
			}
			old, _ := store.Get("old")
			recovery, _ := store.Get("recovery")
			if old.Lanes["lane-a"].State != LaneCancelled || old.Lanes["lane-b"].State != LanePending ||
				recovery.Lanes["lane-a"].State != LanePending || recovery.Lanes["lane-b"].State != LanePending {
				t.Fatalf("scoped cancellation affected unrelated work: old=%+v recovery=%+v", old.Lanes, recovery.Lanes)
			}
			request.Attempt = 0
			if service.Cancel(context.Background(), request) == nil {
				t.Fatal("accepted incomplete attempt scope")
			}
			request.LaneID, request.Attempt = "", 1
			if service.Cancel(context.Background(), request) == nil {
				t.Fatal("accepted attempt without lane")
			}
			request.LaneID, request.SchemaVersion = "lane-a", "unsupported"
			if service.Cancel(context.Background(), request) == nil {
				t.Fatal("accepted unsupported cancellation schema")
			}
		})
	}
}

func TestServiceReportsWorkerRejectionAsTerminalRecovery(t *testing.T) {
	now := time.Now().UTC()
	control := &testControl{rejectOffers: true}
	dispatcher := testDispatcher(t, now, control)
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	sink := &testRoomSink{}
	service.RegisterSink(sink)
	batch := testBatch(t, now)
	batch.Lanes = batch.Lanes[:1]
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	lane := record.Lanes[batch.Lanes[0].LaneID]
	result := sink.only(t)
	if lane.State != LaneCompleted || result.ExecutionStage != "terminal" || result.WorkerAcknowledgedAt != nil ||
		result.ExecutableLeaseIssuedAt == nil || len(result.Missing) != 1 || len(result.Failures) != 1 ||
		result.Failures[0].Origin != "orchestrator" || result.Failures[0].Code != "worker_dispatch_failed" {
		t.Fatalf("lane=%+v result=%+v", lane, result)
	}
}

func TestServiceReportsFullyUnprovisionedLaneAsTerminalRecovery(t *testing.T) {
	now := time.Now().UTC()
	control := &testControl{}
	dispatcher := testDispatcher(t, now, control)
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(&targetRejectingProvisioner{testProvisioner: newTestProvisioner(t, now)})
	sink := &testRoomSink{}
	service.RegisterSink(sink)
	batch := testBatch(t, now)
	batch.Lanes = batch.Lanes[:1]
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	lane := record.Lanes[batch.Lanes[0].LaneID]
	result := sink.only(t)
	if lane.State != LaneCompleted || control.count() != 0 || result.ExecutionStage != "terminal" ||
		result.ExecutableLeaseIssuedAt != nil || len(result.Missing) != 1 || len(result.Failures) != 1 ||
		result.Failures[0].Origin != "room_coordinator" || result.Failures[0].Code != "target_tunnel_unavailable" {
		t.Fatalf("lane=%+v result=%+v", lane, result)
	}
	if result.SourceReceipts == nil || result.TargetReceipts == nil || result.FinalTargetReceipts == nil {
		t.Fatalf("room result receipt arrays must not be nil: %+v", result)
	}
}

func testBatch(t *testing.T, now time.Time) contracts.RoomTaskOfferBatch {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	target := contracts.RoomTransferTarget{MemberID: "target-1", ReceiptPublicKey: base64.RawURLEncoding.EncodeToString(publicKey)}
	lanes := make([]contracts.RoomSourceLane, 0, 2)
	for chunk := int64(0); chunk < 2; chunk++ {
		laneID := "lane-a"
		if chunk == 1 {
			laneID = "lane-b"
		}
		base := contracts.TunnelLeaseIntent{TransferID: "transfer-1", LaneID: laneID, Attempt: 1,
			ChunkStart: chunk, ChunkEnd: chunk, OrchestratorID: "orchestrator-1",
			RequiredWorkerCapability: contracts.RoomTransferE2EECapability, ExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano), Signature: "signed"}
		source := base
		source.IntentID, source.Role = "source-"+laneID, contracts.TunnelLeaseRoleSourceRead
		destination := base
		destination.IntentID, destination.Role, destination.TargetMemberID = "target-"+laneID, contracts.TunnelLeaseRoleTargetWrite, target.MemberID
		lanes = append(lanes, contracts.RoomSourceLane{LaneID: laneID, Attempt: 1, ChunkStart: chunk, ChunkEnd: chunk,
			TargetMemberIDs: []string{target.MemberID}, SourceIntent: source, TargetIntents: []contracts.TunnelLeaseIntent{destination}})
	}
	return contracts.RoomTaskOfferBatch{Type: "room_task_offer_batch", SchemaVersion: contracts.RoomTransferSchemaVersion,
		BatchID: "batch-1", RoomID: "room-1", ChannelID: "channel-1", PublicationID: "publication-1",
		TransferID: "transfer-1", SnapshotVersion: 1,
		Protection:    contracts.RoomTransferProtection{Scheme: contracts.RoomTransferProtectionScheme, KeyEpoch: 1},
		FileSizeBytes: 16, ChunkSizeBytes: 8, ChunkCount: 2,
		Targets: []contracts.RoomTransferTarget{target}, Lanes: lanes, OfferExpiresAt: now.Add(time.Hour)}
}

func testDispatcher(t *testing.T, now time.Time, control *testControl, workers ...string) *dispatch.Service {
	service, _ := testDispatcherRegistry(t, now, control, workers...)
	return service
}

var testRoomCapabilities = []string{contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability, contracts.RoomTransferE2EECapability}

var testFreeResources = domain.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30, BandwidthMbps: 1000, Connections: 1000, Streams: 100}

func testDispatcherRegistry(t *testing.T, now time.Time, control *testControl, workers ...string) (*dispatch.Service, *registry.Registry) {
	t.Helper()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) == 0 {
		workers = []string{"worker-1"}
	}
	for index, workerID := range workers {
		nodeID := fmt.Sprintf("node-%d", index+1)
		if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: workerID,
			NodeID: nodeID, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		reportWorker(t, workerRegistry, workerID, nodeID, testRoomCapabilities, testFreeResources, now)
	}
	service, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, control, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	return service, workerRegistry
}

func reportWorker(t *testing.T, workerRegistry *registry.Registry, workerID, nodeID string, capabilities []string, available domain.Resources, now time.Time) {
	t.Helper()
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: workerID, NodeID: nodeID,
		Status: "active", Capabilities: capabilities, ObservedAt: now, Available: available}, now); err != nil {
		t.Fatal(err)
	}
}

type testControl struct {
	mu           sync.Mutex
	offers       []domain.Spec
	cancels      int
	rejectOffers bool
}

func (c *testControl) Connected(string) bool { return true }
func (c *testControl) Offer(_ context.Context, _ string, spec domain.Spec) (runtime.Decision, error) {
	c.mu.Lock()
	c.offers = append(c.offers, spec)
	reject := c.rejectOffers
	c.mu.Unlock()
	if reject {
		return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Reason: "capacity changed"}, nil
	}
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (c *testControl) count() int                                          { c.mu.Lock(); defer c.mu.Unlock(); return len(c.offers) }
func (c *testControl) cancelCount() int                                    { c.mu.Lock(); defer c.mu.Unlock(); return c.cancels }
func (c *testControl) Commit(context.Context, string, domain.Commit) error { return nil }
func (c *testControl) Cancel(context.Context, string, string, string) error {
	c.mu.Lock()
	c.cancels++
	c.mu.Unlock()
	return nil
}
func (c *testControl) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (c *testControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }

type testProvisioner struct {
	mu            sync.Mutex
	calls         int
	active        int
	maxConcurrent int
	now           time.Time
	publicKey     string
}

func newTestProvisioner(t *testing.T, now time.Time) *testProvisioner {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &testProvisioner{now: now, publicKey: base64.RawURLEncoding.EncodeToString(publicKey)}
}
func (p *testProvisioner) count() int { p.mu.Lock(); defer p.mu.Unlock(); return p.calls }
func (p *testProvisioner) Redeem(_ context.Context, request RedeemRequest) (contracts.TunnelLease, error) {
	p.mu.Lock()
	p.calls++
	p.active++
	if p.active > p.maxConcurrent {
		p.maxConcurrent = p.active
	}
	p.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return contracts.TunnelLease{LeaseID: "lease-" + request.Intent.IntentID, IntentID: request.Intent.IntentID,
		Role: request.Intent.Role, TargetMemberID: request.Intent.TargetMemberID, Protocol: contracts.RoomTransferDirectCapability,
		Endpoints:      []contracts.TunnelLeaseEndpoint{{URL: "https://tunnel.invalid/" + request.Intent.IntentID}},
		AgentPublicKey: p.publicKey, ExpiresAt: p.now.Add(time.Hour)}, nil
}

type targetRejectingProvisioner struct{ *testProvisioner }

func (p *targetRejectingProvisioner) Redeem(ctx context.Context, request RedeemRequest) (contracts.TunnelLease, error) {
	if request.Intent.Role == contracts.TunnelLeaseRoleTargetWrite {
		return contracts.TunnelLease{}, errors.New("destination capacity changed")
	}
	return p.testProvisioner.Redeem(ctx, request)
}

type testRoomSink struct {
	mu      sync.Mutex
	results []contracts.RoomTaskResult
}

func (s *testRoomSink) SubmitRoomTaskResult(_ context.Context, result contracts.RoomTaskResult) error {
	s.mu.Lock()
	s.results = append(s.results, result)
	s.mu.Unlock()
	return nil
}

func (s *testRoomSink) only(t *testing.T) contracts.RoomTaskResult {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.results) != 1 {
		t.Fatalf("room results = %d, want 1", len(s.results))
	}
	return s.results[0]
}

func stalledRecord(batchID, workerID, reason string, updatedAt time.Time) Record {
	return Record{Batch: contracts.RoomTaskOfferBatch{BatchID: batchID, TransferID: "transfer-1", SchemaVersion: contracts.RoomTransferSchemaVersion},
		Lanes: map[string]LaneRecord{"lane-a": {LaneID: "lane-a", WorkerID: workerID, State: LaneCancelled, Error: reason}}, UpdatedAt: updatedAt}
}

func TestRoomLaneRetryAvoidsTheWorkerThatStalled(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	if err := store.Put(stalledRecord("batch-0", "worker-1", "attempt_progress_timeout", now.Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}, "worker-1", "worker-2"), store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	service.RegisterSink(&testRoomSink{})
	batch := testBatch(t, now)
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	for _, lane := range record.Lanes {
		if lane.WorkerID != "worker-2" {
			t.Fatalf("lane %s on %s, want worker-2: worker-1 stalled on this transfer", lane.LaneID, lane.WorkerID)
		}
	}
}

func TestRoomLaneRetryFallsBackToTheOnlyWorker(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	if err := store.Put(stalledRecord("batch-0", "worker-1", "attempt_progress_slow", now.Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	service.RegisterSink(&testRoomSink{})
	batch := testBatch(t, now)
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	for _, lane := range record.Lanes {
		if lane.WorkerID != "worker-1" || lane.State != LaneDispatched {
			t.Fatalf("lane %+v, want dispatched on worker-1", lane)
		}
	}
}

func testBusyRetry(t *testing.T, now func() time.Time, waitRetry time.Duration) (*Service, *registry.Registry, *testControl, *MemoryStore, contracts.RoomTaskOfferBatch) {
	t.Helper()
	store := NewMemoryStore()
	if err := store.Put(stalledRecord("batch-0", "worker-1", "attempt_progress_timeout", now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	control := &testControl{}
	dispatcher, workerRegistry := testDispatcherRegistry(t, now(), control, "worker-1", "worker-2")
	reportWorker(t, workerRegistry, "worker-2", "node-2", testRoomCapabilities, domain.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30,
		BandwidthMbps: 1, Connections: 1000, Streams: 100}, now())
	service, err := NewService(Config{Now: now, WaitRetry: waitRetry}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now()))
	service.RegisterSink(&testRoomSink{})
	batch := testBatch(t, now())
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	for _, lane := range record.Lanes {
		if lane.WorkerID != "" || lane.State != LanePending {
			t.Fatalf("lane %+v, want it waiting for busy worker-2, not on stalled worker-1", lane)
		}
	}
	if control.count() != 0 {
		t.Fatalf("offers = %d, want none while worker-2 is busy", control.count())
	}
	return service, workerRegistry, control, store, batch
}

func TestRoomLaneRetryWaitsForABusyWorker(t *testing.T) {
	now := time.Now().UTC()
	_, workerRegistry, _, store, batch := testBusyRetry(t, func() time.Time { return now }, 10*time.Millisecond)
	reportWorker(t, workerRegistry, "worker-2", "node-2", testRoomCapabilities, testFreeResources, now)
	deadline := time.Now().Add(5 * time.Second)
	for {
		record, _ := store.Get(batch.BatchID)
		placed := 0
		for _, lane := range record.Lanes {
			if lane.State == LaneDispatched {
				if lane.WorkerID != "worker-2" {
					t.Fatalf("lane %s on %s, want worker-2", lane.LaneID, lane.WorkerID)
				}
				placed++
			}
		}
		if placed == len(record.Lanes) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lanes %+v, want both dispatched on worker-2 once it freed up", record.Lanes)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRoomLaneRetryFallsBackAfterTheBusyWait(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now().UTC()
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	service, _, _, store, batch := testBusyRetry(t, now, time.Hour)
	mu.Lock()
	clock = clock.Add(busyWait - time.Second)
	mu.Unlock()
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	for _, lane := range record.Lanes {
		if lane.WorkerID != "" {
			t.Fatalf("lane %+v placed before busyWait", lane)
		}
	}
	mu.Lock()
	clock = clock.Add(time.Second)
	mu.Unlock()
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ = store.Get(batch.BatchID)
	for _, lane := range record.Lanes {
		if lane.WorkerID != "worker-1" || lane.State != LaneDispatched {
			t.Fatalf("lane %+v, want dispatched on worker-1 after busyWait", lane)
		}
	}
}

func TestRoomLaneRetryDoesNotWaitForAWorkerThatCannotTakeIt(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	if err := store.Put(stalledRecord("batch-0", "worker-1", "attempt_progress_timeout", now.Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	dispatcher, workerRegistry := testDispatcherRegistry(t, now, &testControl{}, "worker-1", "worker-2")
	reportWorker(t, workerRegistry, "worker-2", "node-2", []string{contracts.RoomStorageCapability}, testFreeResources, now)
	service, err := NewService(Config{Now: func() time.Time { return now }, WaitRetry: time.Hour}, dispatcher, store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	service.RegisterSink(&testRoomSink{})
	batch := testBatch(t, now)
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	for _, lane := range record.Lanes {
		if lane.WorkerID != "worker-1" || lane.State != LaneDispatched {
			t.Fatalf("lane %+v, want dispatched on worker-1: worker-2 cannot carry a room transfer", lane)
		}
	}
}

func TestStalledWorkersReadOnlyRecentStallsOfTheTransfer(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	other := stalledRecord("batch-other", "worker-5", "attempt_progress_timeout", now)
	other.Batch.TransferID = "transfer-2"
	for _, record := range []Record{
		stalledRecord("batch-a", "worker-2", "attempt_progress_timeout", now.Add(-time.Minute)),
		stalledRecord("batch-b", "worker-1", "attempt_progress_slow", now.Add(-2*time.Minute)),
		stalledRecord("batch-c", "worker-3", "transfer_expired", now),
		stalledRecord("batch-d", "worker-4", "attempt_progress_timeout", now.Add(-stallMemory-time.Minute)),
		stalledRecord("batch-1", "worker-6", "attempt_progress_timeout", now),
		other,
	} {
		if err := store.Put(record); err != nil {
			t.Fatal(err)
		}
	}
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	got := service.stalledWorkers(testBatch(t, now), now)
	if fmt.Sprint(got) != "[worker-1 worker-2]" {
		t.Fatalf("stalledWorkers = %v, want [worker-1 worker-2]", got)
	}
}

func TestRoomLaneRetryAvoidsTheWorkerThatFailed(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}, "worker-1"), store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	sink := &testRoomSink{}
	service.RegisterSink(sink)
	first := testBatch(t, now)
	first.BatchID = "batch-0"
	if err := service.Submit(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(first.BatchID)
	lane := record.Lanes["lane-a"]
	if lane.WorkerID != "worker-1" || lane.WorkloadKey == "" {
		t.Fatalf("lane-a %+v, want dispatched on worker-1", lane)
	}
	if err := service.DeliverResult(context.Background(), dispatch.Record{WorkloadKey: lane.WorkloadKey},
		domain.Result{State: domain.StateFailed, ErrorMessage: "room transfer runtime unavailable"}); err != nil {
		t.Fatal(err)
	}
	record, _ = store.Get(first.BatchID)
	if !record.Lanes["lane-a"].WorkerFailed || record.Lanes["lane-b"].WorkerFailed {
		t.Fatalf("lanes %+v, want lane-a's Worker failure recorded and lane-b's none", record.Lanes)
	}
	if got := service.stalledWorkers(testBatch(t, now), now); fmt.Sprint(got) != "[worker-1]" {
		t.Fatalf("stalledWorkers = %v, want [worker-1]", got)
	}
}
