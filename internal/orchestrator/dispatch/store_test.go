package dispatch

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestFileStoreCompactsOldDeliveredTasks(t *testing.T) {
	store, err := OpenFileStore(filepath.Join(t.TempDir(), "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	for index := 0; index < maxRetainedSettledTasks+3; index++ {
		key := fmt.Sprintf("done-%03d/attempt-1", index)
		store.records[key] = Record{WorkloadKey: key, ExternalID: fmt.Sprintf("external-%03d", index),
			Source: SourceRoomMedia, State: StateCompleted, UpstreamDelivered: true,
			Spec:      domain.Spec{WorkloadID: fmt.Sprintf("done-%03d", index), AttemptID: "attempt-1"},
			CreatedAt: base.Add(time.Duration(index) * time.Second), UpdatedAt: base.Add(time.Duration(index) * time.Second)}
	}
	activeKey := "active/attempt-1"
	store.records[activeKey] = Record{WorkloadKey: activeKey, ExternalID: "active", Source: SourceRoomMedia,
		State: StateRunning, Spec: domain.Spec{WorkloadID: "active", AttemptID: "attempt-1"},
		CreatedAt: base, UpdatedAt: base}
	if err := store.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if got := len(store.List()); got != maxRetainedSettledTasks+1 {
		t.Fatalf("records=%d, want %d", got, maxRetainedSettledTasks+1)
	}
	if _, ok := store.Get(activeKey); !ok {
		t.Fatal("active task was pruned")
	}
	if _, ok := store.Get("done-000/attempt-1"); ok {
		t.Fatal("oldest delivered task was retained")
	}
}
