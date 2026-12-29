package roomworkload

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileStoreFindByWorkloadAcrossRestartAndReplacement(t *testing.T) {
	type record = Record[string, string, string, string, string, string]
	path := filepath.Join(t.TempDir(), "workloads.json")
	store, err := OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	makeRecord := func(workloadKey string) record {
		return record{Definition: RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1"},
			Attempts: map[string]RoomAttempt[string, string, string, string, string]{
				"unit-1": {WorkloadKey: workloadKey},
			}}
	}
	if err := store.Put(makeRecord("workload-1/attempt-1")); err != nil {
		t.Fatal(err)
	}
	store, err = OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	got, unitID, found := store.FindByWorkload("workload-1/attempt-1")
	if !found || got.Definition.ID != "definition-1" || unitID != "unit-1" {
		t.Fatalf("reopened workload lookup: found=%v definition=%q unit=%q", found, got.Definition.ID, unitID)
	}
	if err := store.Put(makeRecord("workload-1/attempt-2")); err != nil {
		t.Fatal(err)
	}
	if _, _, found := store.FindByWorkload("workload-1/attempt-1"); found {
		t.Fatal("replaced attempt remained in the index")
	}
	if _, _, found := store.FindByWorkload("workload-1/attempt-2"); !found {
		t.Fatal("replacement attempt missing from the index")
	}
}

func TestFileStoreCompactsConfirmedTerminalHistoryAndRebuildsIndex(t *testing.T) {
	type record = Record[string, string, string, string, string, string]
	path := filepath.Join(t.TempDir(), "workloads.json")
	now := time.Now().UTC()
	makeRecord := func(id string, state AttemptState, delivered bool) record {
		return record{Definition: RoomWorkloadDefinition[string]{ID: id, RoomID: "room-1"},
			UpstreamDelivered: delivered, UpdatedAt: now,
			Attempts: map[string]RoomAttempt[string, string, string, string, string]{
				"unit-1": {WorkloadKey: id + "/attempt-1", State: state}}}
	}
	records := make(map[string]record)
	for index := range 260 {
		id := fmt.Sprintf("done-%03d", index)
		value := makeRecord(id, AttemptCompleted, true)
		value.UpdatedAt = now.Add(time.Duration(index) * time.Second)
		records[id] = value
	}
	for _, value := range []record{makeRecord("active", AttemptDispatched, false),
		makeRecord("pending-result", AttemptFailed, false), makeRecord("delivered-active", AttemptDispatched, true)} {
		records[value.Definition.ID] = value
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
	if len(store.List()) != 259 {
		t.Fatalf("retained %d records", len(store.List()))
	}
	if err := store.Put(records["active"]); err != nil {
		t.Fatal(err)
	}
	store, err = OpenFileStore[string, string, string, string, string, string](path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"active", "pending-result", "delivered-active", "done-259"} {
		if _, _, found := store.FindByWorkload(id + "/attempt-1"); !found {
			t.Fatalf("lost %s", id)
		}
	}
	for index := range 4 {
		id := fmt.Sprintf("done-%03d", index)
		if _, found := store.Get(id); found {
			t.Fatalf("old history %s retained", id)
		}
		if _, _, found := store.FindByWorkload(id + "/attempt-1"); found {
			t.Fatalf("stale index for %s", id)
		}
	}
	if len(store.workloads) != 259 {
		t.Fatalf("workload index grew to %d", len(store.workloads))
	}
}
