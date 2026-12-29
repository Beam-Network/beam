package roomworkload

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type journalRecord = Record[string, string, string, string, string, string]

func pendingJournalRecord(id, workload string) journalRecord {
	return journalRecord{Definition: RoomWorkloadDefinition[string]{ID: id, RoomID: "room"},
		Attempts: map[string]RoomAttempt[string, string, string, string, string]{"unit": {State: AttemptDispatched, WorkloadKey: workload}}}
}

func TestJournalPreservesPendingHistoryWithoutSnapshotRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "message.json")
	records := make(map[string]journalRecord)
	for i := range 4000 {
		id := fmt.Sprintf("pending-%d", i)
		records[id] = pendingJournalRecord(id, id+"/attempt")
	}
	encoded, err := json.Marshal(fileSnapshot[string, string, string, string, string, string]{Version: 1, Records: records})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(pendingJournalRecord("new", "new/attempt")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(snapshot, encoded) {
		t.Fatal("admission rewrote retained history")
	}
	wal, err := os.ReadFile(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	if len(wal) > 4096 {
		t.Fatalf("single mutation wrote %d bytes", len(wal))
	}
	reopened, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.List()) != 4001 {
		t.Fatalf("lost pending records: %d", len(reopened.List()))
	}
	if _, _, ok := reopened.FindByWorkload("new/attempt"); !ok {
		t.Fatal("durable dispatch key missing after restart")
	}
}

func TestJournalTruncatesOnlyInterruptedSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "message.json")
	store, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(pendingJournalRecord("first", "first/attempt")); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path+".wal", os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"record":`); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	store, err = OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := store.FindByWorkload("first/attempt"); !ok {
		t.Fatal("complete frame was lost")
	}
	if err := store.Put(pendingJournalRecord("second", "second/attempt")); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.List()) != 2 {
		t.Fatalf("replayed %d records", len(reopened.List()))
	}
}

func TestJournalCompactionPreservesConcurrentTailAndReplacementIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "message.json")
	store, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	for worker := range 4 {
		writers.Add(1)
		go func(worker int) {
			defer writers.Done()
			for i := range 140 {
				id := fmt.Sprintf("pending-%d-%d", worker, i)
				if err := store.Put(pendingJournalRecord(id, id+"/first")); err != nil {
					t.Error(err)
					return
				}
				if i == 139 {
					if err := store.Put(pendingJournalRecord(id, id+"/second")); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}(worker)
	}
	writers.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for {
		store.mu.RLock()
		compacting := store.compacting
		store.mu.RUnlock()
		if !compacting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("snapshot compaction did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	reopened, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.List()) != 560 {
		t.Fatalf("retained %d records", len(reopened.List()))
	}
	for worker := range 4 {
		id := fmt.Sprintf("pending-%d-139", worker)
		if _, _, ok := reopened.FindByWorkload(id + "/first"); ok {
			t.Fatal("replaced dispatch key retained")
		}
		if _, _, ok := reopened.FindByWorkload(id + "/second"); !ok {
			t.Fatal("concurrent tail lost replacement key")
		}
	}
}
