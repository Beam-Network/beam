package roomtransfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestCheckpointSurvivesTransientCoreFailureAndServiceRestart(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	service, batch, checkpoint := checkpointReplayFixture(t, &now, store)
	unavailable := &checkpointReplaySink{err: errors.New("Core transport temporarily unavailable")}
	service.RegisterSink(unavailable)
	if err := service.DeliverCheckpoint(context.Background(), checkpoint); err == nil {
		t.Fatal("transient failure was hidden")
	}
	if len(unavailable.results) != 1 {
		t.Fatal("checkpoint did not reach Core submission")
	}
	want := unavailable.results[0]

	encoded, err := json.Marshal(store.List())
	if err != nil {
		t.Fatal(err)
	}
	var restored []Record
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	store = NewMemoryStore()
	for _, record := range restored {
		if err := store.Put(record); err != nil {
			t.Fatal(err)
		}
	}
	service, err = NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	recovered := &checkpointReplaySink{}
	service.RegisterSink(recovered)
	now = now.Add(5 * time.Second)
	service.Replay(context.Background())
	if len(recovered.results) != 1 {
		t.Fatalf("retained checkpoint replayed %d times, want 1", len(recovered.results))
	}
	if !reflect.DeepEqual(want, recovered.results[0]) {
		t.Fatal("replay changed the original result ID, timestamp or evidence")
	}
	service.Replay(context.Background())
	if err := service.DeliverCheckpoint(context.Background(), checkpoint); err != nil {
		t.Fatal(err)
	}
	if len(recovered.results) != 1 {
		t.Fatal("acknowledged checkpoint was sent again")
	}
	record, _ := store.Get(batch.BatchID)
	if !record.Lanes[checkpointLaneID].ReportedResultIDs[want.ResultID] {
		t.Fatal("upstream acknowledgement was not retained")
	}
}

const checkpointLaneID = "lane-a"

type checkpointReplaySink struct {
	err     error
	results []contracts.RoomTaskResult
}

func (s *checkpointReplaySink) SubmitRoomTaskResult(_ context.Context, result contracts.RoomTaskResult) error {
	s.results = append(s.results, result)
	return s.err
}

func checkpointReplayFixture(t *testing.T, now *time.Time, store Store) (*Service, contracts.RoomTaskOfferBatch, domain.Checkpoint) {
	t.Helper()
	service, err := NewService(Config{Now: func() time.Time { return *now }}, testDispatcher(t, *now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(newTestProvisioner(t, *now))
	service.RegisterSink(&checkpointReplaySink{})
	batch := testBatch(t, *now)
	batch.Lanes = batch.Lanes[:1]
	if err := service.Submit(context.Background(), batch); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(batch.BatchID)
	key := strings.SplitN(record.Lanes[checkpointLaneID].WorkloadKey, "/", 2)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	lane := record.Lanes[checkpointLaneID]
	lane.SourceLease.AgentPublicKey = base64.RawURLEncoding.EncodeToString(publicKey)
	record.Lanes[checkpointLaneID] = lane
	if err := store.Put(record); err != nil {
		t.Fatal(err)
	}
	receipt := contracts.SourceRangeReceipt{ReceiptID: "source-receipt-1", TransferID: batch.TransferID, LaneID: checkpointLaneID,
		ChunkIndex: 0, Offset: 0, Length: 8, RangeSHA256: strings.Repeat("a", 64), LeaseID: lane.SourceLease.LeaseID,
		CompletedAt: *now, AgentPublicKey: lane.SourceLease.AgentPublicKey}
	message := "beam:room-source-range-receipt\x00" + strings.Join([]string{receipt.ReceiptID, receipt.TransferID, receipt.LaneID,
		fmt.Sprint(receipt.ChunkIndex), fmt.Sprint(receipt.Offset), fmt.Sprint(receipt.Length), receipt.RangeSHA256, receipt.LeaseID,
		receipt.CompletedAt.Format(time.RFC3339Nano), receipt.AgentPublicKey}, "\n")
	receipt.AgentSignature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(privateKey, []byte(message)))
	payload, err := json.Marshal(map[string]any{"source_receipts": map[int64]contracts.SourceRangeReceipt{0: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	return service, batch, domain.Checkpoint{WorkloadID: key[0], AttemptID: key[1], Kind: domain.KindRoomTransfer,
		Schema: contracts.RoomTransferSchemaVersion, Sequence: 1, Payload: payload}
}

func TestCheckpointKeepsOnlyLatestSequenceUntilCoreRecovers(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	service, batch, checkpoint := checkpointReplayFixture(t, &now, store)
	sink := &checkpointReplaySink{err: errors.New("disconnected")}
	service.RegisterSink(sink)
	for _, sequence := range []uint64{1, 3, 2, 3} {
		checkpoint.Sequence = sequence
		_ = service.DeliverCheckpoint(context.Background(), checkpoint)
	}
	if len(sink.results) != 2 {
		t.Fatalf("older/duplicate sequence submitted: %d calls", len(sink.results))
	}
	record, _ := store.Get(batch.BatchID)
	if record.Lanes[checkpointLaneID].Checkpoint.Sequence != 3 {
		t.Fatal("latest sequence was replaced")
	}
	sink.err = nil
	service.Replay(context.Background())
	if len(sink.results) != 3 || sink.results[2].ResultID != resultID(batch.TransferID, checkpointLaneID, 1, "checkpoint:3") {
		t.Fatal("latest checkpoint was not retried")
	}
	service.Replay(context.Background())
	if len(sink.results) != 3 {
		t.Fatal("acknowledged checkpoint retried")
	}
}

func TestCheckpointStopsRetryAfterAssignmentEndsOrCoreRefuses(t *testing.T) {
	for _, ending := range []string{"cancelled", "expired", "terminal_result", "core_refusal"} {
		t.Run(ending, func(t *testing.T) {
			now := time.Now().UTC()
			store := NewMemoryStore()
			service, batch, checkpoint := checkpointReplayFixture(t, &now, store)
			sink := &checkpointReplaySink{err: errors.New("disconnected")}
			service.RegisterSink(sink)
			if ending == "core_refusal" {
				sink.err = dispatch.TerminalDelivery(errors.New("stale_attempt"))
			}
			if err := service.DeliverCheckpoint(context.Background(), checkpoint); err == nil {
				t.Fatal("missing submission failure")
			}
			sink.err = nil
			switch ending {
			case "cancelled":
				if err := service.Cancel(context.Background(), contracts.RoomTaskCancel{Type: "room_task_cancel", SchemaVersion: batch.SchemaVersion, TransferID: batch.TransferID, Reason: "cancelled", CancelledAt: now}); err != nil {
					t.Fatal(err)
				}
			case "expired":
				now = batch.OfferExpiresAt
			case "terminal_result":
				record, _ := store.Get(batch.BatchID)
				lane := record.Lanes[checkpointLaneID]
				lane.State = LaneCompleted
				record.Lanes[checkpointLaneID] = lane
				if err := store.Put(record); err != nil {
					t.Fatal(err)
				}
			}
			service.Replay(context.Background())
			service.Replay(context.Background())
			if len(sink.results) != 1 {
				t.Fatal("ended/refused checkpoint retried")
			}
			record, _ := store.Get(batch.BatchID)
			delivery := record.Lanes[checkpointLaneID].Checkpoint
			if delivery.Pending || delivery.Error == "" {
				t.Fatal("stopped checkpoint evidence/error not retained")
			}
			if record.Lanes[checkpointLaneID].ReportedResultIDs[delivery.Result.ResultID] {
				t.Fatal("refused checkpoint marked acknowledged")
			}
		})
	}
}

func TestInvalidCheckpointEvidenceNeverEntersRetryStore(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore()
	service, batch, checkpoint := checkpointReplayFixture(t, &now, store)
	checkpoint.Payload = json.RawMessage(strings.Replace(string(checkpoint.Payload), "source-receipt-1", "tampered", 1))
	sink := &checkpointReplaySink{}
	service.RegisterSink(sink)
	if err := service.DeliverCheckpoint(context.Background(), checkpoint); err == nil {
		t.Fatal("tampered receipt accepted")
	}
	service.Replay(context.Background())
	record, _ := store.Get(batch.BatchID)
	if len(sink.results) != 0 || record.Lanes[checkpointLaneID].Checkpoint != nil {
		t.Fatal("invalid evidence retained or submitted")
	}
}

func TestCheckpointPersistsBeforeExternalSubmission(t *testing.T) {
	now := time.Now().UTC()
	store := &checkpointFailingStore{Store: NewMemoryStore()}
	service, _, checkpoint := checkpointReplayFixture(t, &now, store)
	store.fail = true
	sink := &checkpointReplaySink{}
	service.RegisterSink(sink)
	if err := service.DeliverCheckpoint(context.Background(), checkpoint); err == nil {
		t.Fatal("persistence failure hidden")
	}
	if len(sink.results) != 0 {
		t.Fatal("Core called before checkpoint persistence")
	}
}

type checkpointFailingStore struct {
	Store
	fail bool
}

func (s *checkpointFailingStore) Put(record Record) error {
	if s.fail {
		return errors.New("checkpoint store unavailable")
	}
	return s.Store.Put(record)
}

func TestCheckpointReopensFromFileStoreAfterTransientFailure(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("existing FileStore directory fsync requires Unix")
	}
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "rooms.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	service, _, checkpoint := checkpointReplayFixture(t, &now, store)
	sink := &checkpointReplaySink{err: errors.New("disconnected")}
	service.RegisterSink(sink)
	if err := service.DeliverCheckpoint(context.Background(), checkpoint); err == nil {
		t.Fatal("missing failure")
	}
	store, err = OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	service, err = NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	recovered := &checkpointReplaySink{}
	service.RegisterSink(recovered)
	service.Replay(context.Background())
	if len(recovered.results) != 1 || !reflect.DeepEqual(recovered.results[0], sink.results[0]) {
		t.Fatal("file store lost or changed checkpoint")
	}
}
