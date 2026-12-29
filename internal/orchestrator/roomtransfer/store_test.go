package roomtransfer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func TestFileStoreKeepsOnlyLiveBatches(t *testing.T) {
	now := time.Now().UTC()
	batch := func(id string, expires time.Time, lanes ...LaneRecord) Record {
		record := Record{Batch: contracts.RoomTaskOfferBatch{BatchID: id, OfferExpiresAt: expires}, Lanes: map[string]LaneRecord{}, CreatedAt: now}
		for _, lane := range lanes {
			record.Lanes[lane.LaneID] = lane
		}
		return record
	}
	done := LaneRecord{LaneID: "lane", State: LaneCompleted}
	running := LaneRecord{LaneID: "lane", State: LaneDispatched}
	pending := LaneRecord{LaneID: "lane", State: LaneCompleted, Checkpoint: &CheckpointDelivery{Sequence: 1, Pending: true}}
	records := []Record{
		batch("live", now.Add(time.Minute), running),
		batch("done-before-expiry", now.Add(time.Minute), done),
		batch("done-expired", now.Add(-time.Second), done, LaneRecord{LaneID: "other", State: LaneCancelled}),
		batch("running-expired", now.Add(-time.Minute), running),
		batch("checkpoint-pending-expired", now.Add(-time.Minute), pending),
		batch("running-expired-long-ago", now.Add(-expiredRecordRetention-time.Minute), running),
	}
	want := []string{"checkpoint-pending-expired", "done-before-expiry", "live", "running-expired"}

	path := filepath.Join(t.TempDir(), "room-transfers.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if err := store.Put(record); err != nil {
			t.Fatal(err)
		}
	}
	if got := batchIDs(store.List()); !equal(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := batchIDs(reopened.List()); !equal(got, want) {
		t.Fatalf("file kept %v, want %v", got, want)
	}

	old := make(map[string]Record, len(records))
	for _, record := range records {
		old[record.Batch.BatchID] = record
	}
	encoded, err := json.Marshal(snapshot{Version: 1, Records: old})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := batchIDs(loaded.List()); !equal(got, want) {
		t.Fatalf("loaded %v, want %v", got, want)
	}
}

func TestFileStoreSizeStopsGrowingWithSettledBatches(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "room-transfers.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(Record{Batch: contracts.RoomTaskOfferBatch{BatchID: "live", OfferExpiresAt: now.Add(time.Hour)},
		Lanes: map[string]LaneRecord{"lane": {LaneID: "lane", State: LaneDispatched}}}); err != nil {
		t.Fatal(err)
	}
	sizes := map[int]int64{}
	for i := 1; i <= 1000; i++ {
		if err := store.Put(settledBatch(i, now)); err != nil {
			t.Fatal(err)
		}
		if i == 10 || i == 1000 {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			sizes[i] = info.Size()
		}
	}
	if got := batchIDs(store.List()); !equal(got, []string{"live"}) {
		t.Fatalf("kept %d batches, want the live one", len(got))
	}
	if sizes[1000] != sizes[10] {
		t.Fatalf("state file grew from %d bytes (10 settled batches) to %d (1,000)", sizes[10], sizes[1000])
	}
}

func BenchmarkFileStorePut(b *testing.B) {
	for _, settled := range []int{10, 1000} {
		b.Run(fmt.Sprintf("settled=%d", settled), func(b *testing.B) {
			now := time.Now().UTC()
			records := map[string]Record{}
			for i := 1; i <= settled; i++ {
				record := settledBatch(i, now)
				records[record.Batch.BatchID] = record
			}
			path := filepath.Join(b.TempDir(), "room-transfers.json")
			encoded, err := json.Marshal(snapshot{Version: 1, Records: records})
			if err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile(path, encoded, 0o600); err != nil {
				b.Fatal(err)
			}
			store, err := OpenFileStore(path)
			if err != nil {
				b.Fatal(err)
			}
			live := Record{Batch: contracts.RoomTaskOfferBatch{BatchID: "live", OfferExpiresAt: now.Add(time.Hour)},
				Lanes: map[string]LaneRecord{"lane": {LaneID: "lane", State: LaneDispatched}}}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				live.UpdatedAt = now.Add(time.Duration(i))
				if err := store.Put(live); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func settledBatch(i int, now time.Time) Record {
	lane := LaneRecord{LaneID: "lane", State: LaneCompleted, WorkerID: "worker-1"}
	for chunk := int64(0); chunk < 32; chunk++ {
		lane.TargetReceipts = append(lane.TargetReceipts, contracts.TargetRangeReceipt{TargetMemberID: "member-2",
			SourceRangeReceipt: contracts.SourceRangeReceipt{ReceiptID: fmt.Sprintf("receipt-%d-%d", i, chunk), ChunkIndex: chunk, RangeSHA256: strings.Repeat("a", 64)}})
	}
	return Record{Batch: contracts.RoomTaskOfferBatch{BatchID: fmt.Sprintf("settled-%04d", i), TransferID: "transfer-1", OfferExpiresAt: now.Add(-time.Minute)},
		Lanes: map[string]LaneRecord{"lane": lane}, CreatedAt: now, UpdatedAt: now}
}

func TestScopedCancellationWritesOnlyTheCancelledBatch(t *testing.T) {
	now := time.Now().UTC()
	store := &countingStore{Store: NewMemoryStore()}
	service, err := NewService(Config{Now: func() time.Time { return now }}, testDispatcher(t, now, &testControl{}), store)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"attempt-1", "attempt-2", "attempt-3"} {
		batch := testBatch(t, now)
		batch.BatchID = id
		batch.Lanes[0].Attempt = int64(i + 1)
		if err := store.Put(Record{Batch: batch, Lanes: map[string]LaneRecord{
			"lane-a": {LaneID: "lane-a", State: LanePending},
			"lane-b": {LaneID: "lane-b", State: LanePending},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	store.puts = 0
	request := contracts.RoomTaskCancel{Type: "room_task_cancel", SchemaVersion: contracts.RoomTransferSchemaVersion,
		TransferID: "transfer-1", LaneID: "lane-a", Attempt: 2, Reason: "attempt_progress_timeout", CancelledAt: now}
	if err := service.Cancel(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if store.puts != 1 {
		t.Fatalf("a scoped cancel wrote %d batches, want 1", store.puts)
	}
	if record, _ := store.Get("attempt-2"); record.Lanes["lane-a"].State != LaneCancelled {
		t.Fatalf("cancelled lane = %+v", record.Lanes["lane-a"])
	}
	store.puts = 0
	if err := service.Cancel(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if store.puts != 0 {
		t.Fatalf("a repeated cancel wrote %d batches, want 0", store.puts)
	}
}

type countingStore struct {
	Store
	puts int
}

func (s *countingStore) Put(record Record) error {
	s.puts++
	return s.Store.Put(record)
}

func batchIDs(records []Record) []string {
	ids := make([]string, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.Batch.BatchID)
	}
	sort.Strings(ids)
	return ids
}

func equal(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
