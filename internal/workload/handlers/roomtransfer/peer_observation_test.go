package roomtransfer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func testPeerObservation(id, address string, firstChunk int64, targetKey ed25519.PrivateKey) contracts.RoomPeerObservation {
	return contracts.RoomPeerObservation{ObservationID: id, TransferID: "transfer-1", LaneID: "lane-1", LeaseID: "target-lease",
		TargetMemberID: "member-b", PeerAddress: address, TCPConnectUS: 2500, FirstChunk: firstChunk,
		ObservedAt:     "2026-12-14T10:00:00.120000000Z",
		AgentPublicKey: base64.RawURLEncoding.EncodeToString(targetKey.Public().(ed25519.PublicKey)),
		AgentSignature: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, ed25519.SignatureSize))}
}

func observedTransfer(now time.Time, chunks int64, sourceKey, targetKey ed25519.PrivateKey) contracts.RoomTransfer {
	return contracts.RoomTransfer{SchemaVersion: contracts.RoomTransferSchemaVersion,
		BatchID: "batch-1", RoomID: "room-1", ChannelID: "channel-1", PublicationID: "transfer-1",
		TransferID: "transfer-1", SnapshotVersion: 1, LaneID: "lane-1", Attempt: 1,
		Protection:    contracts.RoomTransferProtection{Scheme: contracts.RoomTransferProtectionScheme, KeyEpoch: 1},
		FileSizeBytes: 6 * chunks, ChunkSizeBytes: 6, ChunkCount: chunks, ChunkStart: 0, ChunkEnd: chunks - 1,
		SourceLease: directLease("source-lease", contracts.TunnelLeaseRoleSourceRead, "", sourceKey.Public().(ed25519.PublicKey), now),
		Targets: []contracts.RoomTransferDestination{{MemberID: "member-b",
			Lease: directLease("target-lease", contracts.TunnelLeaseRoleTargetWrite, "member-b", targetKey.Public().(ed25519.PublicKey), now)}}}
}

func protectedChunk(transfer contracts.RoomTransfer, plaintext []byte) []byte {
	protected := make([]byte, len(plaintext)+protectedChunkOverhead)
	protected[0] = 1
	binary.BigEndian.PutUint64(protected[1:9], transfer.Protection.KeyEpoch)
	copy(protected[9:], plaintext)
	return protected
}

func TestTargetReceiptKeepsPeerObservationsPerMember(t *testing.T) {
	now := time.Now().UTC()
	_, sourceKey, _ := ed25519.GenerateKey(rand.Reader)
	_, targetKey, _ := ed25519.GenerateKey(rand.Reader)
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	transfer := observedTransfer(now, 2, sourceKey, targetKey)
	active := &session{transfer: transfer, token: "runtime-token", now: func() time.Time { return now },
		chunks: make(map[int64]*chunk), completed: make(map[int64]*completedChunk), expected: 0, changed: make(chan struct{}, 1),
		hold: 200 * time.Millisecond}
	protected := protectedChunk(transfer, []byte("abcdef"))
	source := contracts.SourceRangeReceipt{ReceiptID: "receipt-0", TransferID: transfer.TransferID, LaneID: transfer.LaneID,
		ChunkIndex: 0, Offset: 0, Length: 6, RangeSHA256: digest(protected), LeaseID: transfer.SourceLease.LeaseID, CompletedAt: now}
	signSourceReceipt(&source, sourceKey)
	encodedSource, _ := json.Marshal(source)
	sourceRequest := httptest.NewRequest(http.MethodPost, "/source/chunks/0", bytes.NewReader(protected))
	sourceRequest.Header.Set("Authorization", "Bearer runtime-token")
	sourceRequest.Header.Set("X-Beam-Path-Token", "path-token-source-lease")
	sourceRequest.Header.Set("X-Beam-Source-Receipt", base64.RawURLEncoding.EncodeToString(encodedSource))
	sourceResponse := httptest.NewRecorder()
	active.ServeHTTP(sourceResponse, sourceRequest, []string{"source", "chunks", "0"})
	if sourceResponse.Code != http.StatusNoContent {
		t.Fatalf("source chunk status=%d", sourceResponse.Code)
	}
	receipt := contracts.TargetRangeReceipt{TargetMemberID: "member-b", SourceRangeReceipt: contracts.SourceRangeReceipt{
		ReceiptID: "target-0", TransferID: "transfer-1", LaneID: "lane-1", ChunkIndex: 0, Offset: 0, Length: 6,
		RangeSHA256: active.chunks[0].source.RangeSHA256, LeaseID: "target-lease", CompletedAt: now}}
	signTargetRangeReceipt(&receipt, targetKey)
	post := func(rangeReceipt contracts.TargetRangeReceipt, observation any) int {
		value := map[string]any{"range_receipt": rangeReceipt}
		if observation != nil {
			value["peer_observation"] = observation
		}
		encoded, _ := json.Marshal(value)
		request := httptest.NewRequest(http.MethodPost, "/targets/member-b/chunks/0/receipt", bytes.NewReader(encoded))
		request.Header.Set("Authorization", "Bearer runtime-token")
		request.Header.Set("X-Beam-Path-Token", "path-token-target-lease")
		response := httptest.NewRecorder()
		active.ServeHTTP(response, request, []string{"targets", "member-b", "chunks", "0", "receipt"})
		return response.Code
	}
	kept := func() []string {
		var ids []string
		for _, observation := range active.peerObservations("member-b") {
			ids = append(ids, observation.ObservationID)
		}
		return ids
	}

	tampered := receipt
	tampered.RangeSHA256 = strings.Repeat("0", 64)
	if status := post(tampered, testPeerObservation("rejected", "203.0.113.1", 0, targetKey)); status != http.StatusBadRequest || len(kept()) != 0 {
		t.Fatalf("invalid receipt status=%d kept=%v", status, kept())
	}
	foreignLease := testPeerObservation("foreign-lease", "203.0.113.1", 0, targetKey)
	foreignLease.LeaseID = "source-lease"
	for name, observation := range map[string]any{
		"none":              nil,
		"null":              json.RawMessage("null"),
		"not an object":     "203.0.113.1",
		"wrong field type":  map[string]any{"observation_id": "x", "tcp_connect_us": "slow"},
		"another lease":     foreignLease,
		"another agent key": testPeerObservation("foreign-key", "203.0.113.1", 0, otherKey),
		"address with port": testPeerObservation("port", "203.0.113.1:443", 0, targetKey),
	} {
		if status := post(receipt, observation); status != http.StatusNoContent || len(kept()) != 0 {
			t.Fatalf("%s: status=%d kept=%v", name, status, kept())
		}
	}
	sent := []contracts.RoomPeerObservation{
		testPeerObservation("a-first", "203.0.113.1", 0, targetKey),
		testPeerObservation("b", "2001:db8::2", 0, targetKey),
		testPeerObservation("a-again", "203.0.113.1", 1, targetKey),
		testPeerObservation("c", "203.0.113.3", 1, targetKey),
		testPeerObservation("d", "203.0.113.4", 1, targetKey),
		testPeerObservation("e", "203.0.113.5", 1, targetKey),
	}
	for _, observation := range sent {
		if status := post(receipt, observation); status != http.StatusNoContent {
			t.Fatalf("observation %s status=%d", observation.ObservationID, status)
		}
	}
	if got, want := kept(), []string{"a-first", "b", "c", "d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	if first := active.peerObservations("member-b")[0]; first != sent[0] {
		t.Fatalf("kept observation changed: %+v, sent %+v", first, sent[0])
	}
}

func observedLane(t *testing.T, observations map[int64]contracts.RoomPeerObservation, targetKey ed25519.PrivateKey) (domain.Result, []checkpointValue) {
	t.Helper()
	now := time.Now().UTC()
	_, sourceKey, _ := ed25519.GenerateKey(rand.Reader)
	transfer := observedTransfer(now, 2, sourceKey, targetKey)
	payload, _ := json.Marshal(transfer)
	handler := NewHandler(Config{ListenAddress: "127.0.0.1:0"})
	defer handler.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runtimes := make(chan contracts.DirectRoomTransferRuntime, 1)
	ctx = workloadprogress.WithReporter(ctx, func(outputs map[string]string) {
		var runtime contracts.DirectRoomTransferRuntime
		if json.Unmarshal([]byte(outputs["room_transfer_runtime"]), &runtime) == nil {
			runtimes <- runtime
		}
	})
	saved := make(chan []byte, 32)
	ctx = workloadcheckpoint.WithManager(ctx, &domain.Checkpoint{WorkloadID: "lane", AttemptID: "attempt", Kind: domain.KindRoomTransfer},
		func(checkpoint domain.Checkpoint) error {
			saved <- checkpoint.Payload
			return nil
		})
	type outcome struct {
		result domain.Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := handler.Execute(ctx, domain.Spec{Payload: payload, Identity: domain.Identity{WorkerID: "worker-1"},
			Resources: domain.Resources{MemoryBytes: 96 << 20}})
		done <- outcome{result, err}
	}()
	var runtime contracts.DirectRoomTransferRuntime
	select {
	case runtime = <-runtimes:
	case <-ctx.Done():
		t.Fatal("worker did not publish its room runtime")
	}
	until := func(want int, method, path, pathToken string, header map[string]string, body []byte) {
		for {
			request, _ := http.NewRequestWithContext(ctx, method, runtime.BaseURL+path, bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer "+runtime.AccessToken)
			request.Header.Set("X-Beam-Path-Token", pathToken)
			for name, value := range header {
				request.Header.Set(name, value)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			content, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode == want {
				return
			}
			if response.StatusCode != http.StatusTooEarly || ctx.Err() != nil {
				t.Fatalf("%s %s status=%d body=%s", method, path, response.StatusCode, content)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	var checkpoints []checkpointValue
	awaitCheckpoint := func(index int64) {
		for {
			select {
			case encoded := <-saved:
				var value checkpointValue
				if err := json.Unmarshal(encoded, &value); err != nil {
					t.Fatal(err)
				}
				if len(observations) == 0 && bytes.Contains(encoded, []byte("peer_observations")) {
					t.Fatalf("checkpoint without observations carries the field: %s", encoded)
				}
				checkpoints = append(checkpoints, value)
				if _, ok := value.TargetReceipts[receiptKey("member-b", index)]; ok {
					return
				}
			case <-ctx.Done():
				t.Fatalf("no checkpoint saved chunk %d", index)
			}
		}
	}
	for index := int64(0); index < 2; index++ {
		plaintext := []byte(fmt.Sprintf("chunk%d", index))
		protected := protectedChunk(transfer, plaintext)
		source := contracts.SourceRangeReceipt{ReceiptID: fmt.Sprintf("source-%d", index), TransferID: transfer.TransferID,
			LaneID: transfer.LaneID, ChunkIndex: index, Offset: index * transfer.ChunkSizeBytes, Length: int64(len(plaintext)),
			RangeSHA256: digest(protected), LeaseID: transfer.SourceLease.LeaseID, CompletedAt: now}
		signSourceReceipt(&source, sourceKey)
		encodedSource, _ := json.Marshal(source)
		until(http.StatusNoContent, http.MethodPost, fmt.Sprintf("/source/chunks/%d", index), "path-token-source-lease",
			map[string]string{"X-Beam-Source-Receipt": base64.RawURLEncoding.EncodeToString(encodedSource)}, protected)
		path := fmt.Sprintf("/targets/member-b/chunks/%d", index)
		until(http.StatusOK, http.MethodGet, path, "path-token-target-lease", nil, nil)
		receipt := contracts.TargetRangeReceipt{TargetMemberID: "member-b", SourceRangeReceipt: contracts.SourceRangeReceipt{
			ReceiptID: fmt.Sprintf("target-%d", index), TransferID: transfer.TransferID, LaneID: transfer.LaneID,
			ChunkIndex: index, Offset: index * transfer.ChunkSizeBytes, Length: 6, RangeSHA256: source.RangeSHA256,
			LeaseID: "target-lease", CompletedAt: now}}
		signTargetRangeReceipt(&receipt, targetKey)
		value := targetResponse{RangeReceipt: receipt}
		if observation, ok := observations[index]; ok {
			value.PeerObservation, _ = json.Marshal(observation)
		}
		encoded, _ := json.Marshal(value)
		until(http.StatusNoContent, http.MethodPost, path+"/receipt", "path-token-target-lease", nil, encoded)
		awaitCheckpoint(index)
	}
	var finished outcome
	select {
	case finished = <-done:
	case <-ctx.Done():
		t.Fatal("lane did not finish")
	}
	if finished.err != nil {
		t.Fatal(finished.err)
	}
	return finished.result, checkpoints
}

func TestLaneResultAndCheckpointsCarryPeerObservations(t *testing.T) {
	_, targetKey, _ := ed25519.GenerateKey(rand.Reader)
	first := testPeerObservation("first", "203.0.113.1", 0, targetKey)
	second := testPeerObservation("second", "203.0.113.2", 1, targetKey)
	result, checkpoints := observedLane(t, map[int64]contracts.RoomPeerObservation{0: first, 1: second}, targetKey)
	var reported []contracts.RoomPeerObservation
	if err := json.Unmarshal([]byte(result.Outputs["peer_observations"]), &reported); err != nil {
		t.Fatalf("decode peer_observations: %v", err)
	}
	if !reflect.DeepEqual(reported, []contracts.RoomPeerObservation{first, second}) {
		t.Fatalf("reported %+v", reported)
	}
	last := checkpoints[len(checkpoints)-1]
	if !reflect.DeepEqual(last.PeerObservations["member-b"], []contracts.RoomPeerObservation{first, second}) {
		t.Fatalf("checkpoint observations %+v", last.PeerObservations)
	}
}

func TestLaneWithoutPeerObservationsReportsNone(t *testing.T) {
	_, targetKey, _ := ed25519.GenerateKey(rand.Reader)
	result, _ := observedLane(t, nil, targetKey)
	if _, ok := result.Outputs["peer_observations"]; ok {
		t.Fatalf("lane without observations reported %s", result.Outputs["peer_observations"])
	}
	if len(result.Outputs) != 7 {
		t.Fatalf("outputs=%v", result.Outputs)
	}
}

func TestResumedLaneReportsCheckpointedPeerObservations(t *testing.T) {
	now := time.Now().UTC()
	_, sourceKey, _ := ed25519.GenerateKey(rand.Reader)
	_, targetKey, _ := ed25519.GenerateKey(rand.Reader)
	transfer := observedTransfer(now, 2, sourceKey, targetKey)
	observation := testPeerObservation("restored", "203.0.113.9", 0, targetKey)
	resume := checkpointValue{BatchID: transfer.BatchID, TransferID: transfer.TransferID, LaneID: transfer.LaneID,
		TargetReceipts:   map[string]contracts.TargetRangeReceipt{},
		PeerObservations: map[string][]contracts.RoomPeerObservation{"member-b": {observation}}}
	for index := int64(0); index < 2; index++ {
		receipt := contracts.TargetRangeReceipt{TargetMemberID: "member-b", SourceRangeReceipt: contracts.SourceRangeReceipt{
			ReceiptID: fmt.Sprintf("target-%d", index), TransferID: transfer.TransferID, LaneID: transfer.LaneID,
			ChunkIndex: index, Offset: index * transfer.ChunkSizeBytes, Length: 6, RangeSHA256: strings.Repeat("a", 64),
			LeaseID: "target-lease", CompletedAt: now}}
		signTargetRangeReceipt(&receipt, targetKey)
		resume.TargetReceipts[receiptKey("member-b", index)] = receipt
	}
	encoded, _ := json.Marshal(resume)
	ctx := workloadcheckpoint.WithManager(context.Background(), &domain.Checkpoint{WorkloadID: "lane", AttemptID: "attempt",
		Kind: domain.KindRoomTransfer, Schema: transfer.SchemaVersion, Sequence: 3, Payload: encoded},
		func(domain.Checkpoint) error { return nil })
	payload, _ := json.Marshal(transfer)
	handler := NewHandler(Config{ListenAddress: "127.0.0.1:0"})
	defer handler.Close()
	result, err := handler.Execute(ctx, domain.Spec{Payload: payload, Identity: domain.Identity{WorkerID: "worker-1"},
		Resources: domain.Resources{MemoryBytes: 96 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	var reported []contracts.RoomPeerObservation
	if err := json.Unmarshal([]byte(result.Outputs["peer_observations"]), &reported); err != nil {
		t.Fatalf("decode peer_observations: %v", err)
	}
	if !reflect.DeepEqual(reported, []contracts.RoomPeerObservation{observation}) {
		t.Fatalf("reported %+v", reported)
	}
}
