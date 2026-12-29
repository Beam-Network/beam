package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestFileStorePersistsRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker", "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	record := Record{Spec: domain.Spec{
		WorkloadID: "work-1", AttemptID: "attempt-1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindActionExecute, Class: domain.ClassJob,
		Lease: domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)}, Payload: json.RawMessage(`{}`),
	}, State: domain.StateReserved, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(record.Spec.Key())
	if err != nil {
		t.Fatal(err)
	}
	if got.State != domain.StateReserved || got.Spec.Identity.WorkerID != "worker-1" {
		t.Fatalf("unexpected restored record: %+v", got)
	}
}

func TestFileStoreJournalRestoresLatestStateAndInterruptedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	record := Record{Spec: domain.Spec{WorkloadID: "work-1", AttemptID: "attempt-1"}, State: domain.StateReserved}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	record.State = domain.StateCommitted
	record.PlanVersion = 7
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path+".wal", os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"record":`); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(record.Spec.Key())
	if err != nil || got.State != domain.StateCommitted || got.PlanVersion != 7 {
		t.Fatalf("restored=%+v err=%v", got, err)
	}
	record.State = domain.StateCompleted
	if err := reopened.Save(record); err != nil {
		t.Fatal(err)
	}
	final, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err = final.Get(record.Spec.Key())
	if err != nil || got.State != domain.StateCompleted {
		t.Fatalf("restored=%+v err=%v", got, err)
	}
}

func TestFileStoreAdmissionAppendsOneRecordWithoutRewritingHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 4000; index++ {
		record := Record{Spec: domain.Spec{WorkloadID: fmt.Sprintf("history-%d", index), AttemptID: "attempt-1"}, State: domain.StateCompleted}
		store.records[record.Spec.Key()] = record
	}
	if err := store.persistLocked(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	record := Record{Spec: domain.Spec{WorkloadID: "fresh", AttemptID: "attempt-1"}, State: domain.StateReserved}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	record.State = domain.StateCommitted
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("admission rewrote the historical snapshot")
	}
	journal, err := os.Stat(path + ".wal")
	if err != nil || journal.Size() > 4096 {
		t.Fatalf("journal=%v err=%v", journal, err)
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.List()) != 4001 {
		t.Fatalf("records=%d", len(reopened.List()))
	}
}

func TestFileStoreCompactionRetainsConcurrentMutations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	record := Record{Spec: domain.Spec{WorkloadID: "fresh", AttemptID: "attempt-1"}, State: domain.StateCommitted}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < workloadCompactionOperations+30; i++ {
		record.PlanVersion = uint64(i + 1)
		if err := store.Save(record); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		store.mu.RLock()
		running := store.compacting
		store.mu.RUnlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compaction did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Get(record.Spec.Key())
	if err != nil || got.PlanVersion != record.PlanVersion {
		t.Fatalf("latest mutation lost: %+v err=%v", got, err)
	}
}

func TestFileStoreCompactsOldReceiptCommittedWorkloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker", "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	for index := 0; index < maxRetainedReceiptCommittedWorkloads+3; index++ {
		record := Record{Spec: domain.Spec{WorkloadID: fmt.Sprintf("done-%03d", index), AttemptID: "attempt-1"},
			State: domain.StateReceiptCommitted, CreatedAt: base.Add(time.Duration(index) * time.Second),
			UpdatedAt: base.Add(time.Duration(index) * time.Second)}
		store.records[record.Spec.Key()] = record
	}
	active := Record{Spec: domain.Spec{WorkloadID: "active", AttemptID: "attempt-1"}, State: domain.StateRunning,
		CreatedAt: base, UpdatedAt: base}
	store.records[active.Spec.Key()] = active
	if err := store.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if got := len(store.List()); got != maxRetainedReceiptCommittedWorkloads+1 {
		t.Fatalf("records=%d, want %d", got, maxRetainedReceiptCommittedWorkloads+1)
	}
	if _, err := store.Get(active.Spec.Key()); err != nil {
		t.Fatalf("active workload was pruned: %v", err)
	}
	if _, err := store.Get("done-000/attempt-1"); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("oldest completed workload was retained: %v", err)
	}
	if _, err := store.Get(fmt.Sprintf("done-%03d/attempt-1", maxRetainedReceiptCommittedWorkloads+2)); err != nil {
		t.Fatalf("newest completed workload was pruned: %v", err)
	}
}
