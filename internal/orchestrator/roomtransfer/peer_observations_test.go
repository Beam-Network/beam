package roomtransfer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func testLaneObservation(id, lane, address string, lease contracts.TunnelLease, now time.Time) contracts.RoomPeerObservation {
	return contracts.RoomPeerObservation{ObservationID: id, TransferID: "transfer-1", LaneID: lane, LeaseID: lease.LeaseID,
		TargetMemberID: "target-1", PeerAddress: address, TCPConnectUS: 900, FirstChunk: 0,
		ObservedAt: now.Format(time.RFC3339Nano), AgentPublicKey: lease.AgentPublicKey,
		AgentSignature: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, ed25519.SignatureSize))}
}

func TestRoomResultCarriesLaneBoundPeerObservations(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, now))
	sink := &testRoomSink{}
	service.RegisterSink(sink)
	batch := testBatch(t, now)
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	laneA, laneB := record.Lanes["lane-a"], record.Lanes["lane-b"]
	lease := laneA.TargetLeases["target-1"]
	valid := testLaneObservation("valid", "lane-a", "203.0.113.1", lease, now)
	otherLane := testLaneObservation("other-lane", "lane-b", "203.0.113.2", laneB.TargetLeases["target-1"], now)
	unknownMember := testLaneObservation("unknown-member", "lane-a", "203.0.113.3", lease, now)
	unknownMember.TargetMemberID = "target-9"
	sameAddress := testLaneObservation("same-address", "lane-a", "203.0.113.1", lease, now)
	encoded, _ := json.Marshal([]contracts.RoomPeerObservation{valid, otherLane, unknownMember, sameAddress})
	if err := service.DeliverResult(context.Background(), dispatch.Record{WorkloadKey: laneA.WorkloadKey},
		domain.Result{State: domain.StateCompleted, Outputs: map[string]string{"peer_observations": string(encoded)}}); err != nil {
		t.Fatal(err)
	}
	if err := service.DeliverResult(context.Background(), dispatch.Record{WorkloadKey: laneB.WorkloadKey},
		domain.Result{State: domain.StateCompleted, Outputs: map[string]string{"peer_observations": "{"}}); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	results := append([]contracts.RoomTaskResult(nil), sink.results...)
	sink.mu.Unlock()
	if len(results) != 2 {
		t.Fatalf("room results = %d, want 2", len(results))
	}
	if !reflect.DeepEqual(results[0].PeerObservations, []contracts.RoomPeerObservation{valid}) {
		t.Fatalf("lane-a observations %+v", results[0].PeerObservations)
	}
	wire, _ := json.Marshal(results[0])
	want, _ := json.Marshal([]contracts.RoomPeerObservation{valid})
	if !bytes.Contains(wire, append([]byte(`"peer_observations":`), want...)) {
		t.Fatalf("room_task_result lacks its observations: %s", wire)
	}
	if wire, _ := json.Marshal(results[1]); results[1].PeerObservations != nil || bytes.Contains(wire, []byte("peer_observations")) {
		t.Fatalf("room_task_result without observations carries the field: %s", wire)
	}
}

func TestRoomCheckpointCarriesLaneBoundPeerObservations(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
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
	laneID := batch.Lanes[0].LaneID
	record, _ := store.Get(batch.BatchID)
	lease := record.Lanes[laneID].TargetLeases["target-1"]
	valid := testLaneObservation("valid", laneID, "2001:db8::1", lease, now)
	foreignLease := testLaneObservation("foreign-lease", laneID, "203.0.113.2", lease, now)
	foreignLease.LeaseID = "lease-other"
	payload, _ := json.Marshal(map[string]any{
		"peer_observations": map[string][]contracts.RoomPeerObservation{"target-1": {valid, foreignLease}}})
	workloadID, attemptID := workloadIdentity(batch.BatchID, laneID, batch.SnapshotVersion, batch.Lanes[0].Attempt)
	if err := service.DeliverCheckpoint(context.Background(), domain.Checkpoint{WorkloadID: workloadID, AttemptID: attemptID,
		Kind: domain.KindRoomTransfer, Schema: contracts.RoomTransferSchemaVersion, Sequence: 1, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	result := sink.only(t)
	if !reflect.DeepEqual(result.PeerObservations, []contracts.RoomPeerObservation{valid}) {
		t.Fatalf("checkpoint observations %+v", result.PeerObservations)
	}
}
