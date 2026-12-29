package wcp

import (
	"bytes"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type countingStore struct {
	runtime.Store
	lists int
}

func (s *countingStore) List() []runtime.Record {
	s.lists++
	return s.Store.List()
}

func TestReplayTickReadsOneStoreSnapshot(t *testing.T) {
	now := time.Now().UTC()
	store := &countingStore{Store: runtime.NewMemoryStore()}
	if err := store.Create(runtime.Record{
		Spec: domain.Spec{WorkloadID: "workload-1", AttemptID: "attempt-1"}, State: domain.StateCompleted,
		Progress: &domain.Progress{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateRunning, ObservedAt: now},
		Result: &domain.Result{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateCompleted,
			StartedAt: now.Add(-time.Second), CompletedAt: now},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	client := &Client{config: ClientConfig{Store: store}}
	var wire bytes.Buffer
	sentProgress, sentResults := make(map[string]struct{}), make(map[string]struct{})
	if err := client.replayTick(newFramedConn(&wire), make(map[string]struct{}), sentProgress, sentResults,
		make(map[string]time.Time)); err != nil {
		t.Fatal(err)
	}
	if store.lists != 1 {
		t.Fatalf("one replay tick listed the store %d times, want 1", store.lists)
	}
	if len(sentProgress) != 1 || len(sentResults) != 1 {
		t.Fatalf("replayed %d progress and %d results, want 1 each", len(sentProgress), len(sentResults))
	}
}
