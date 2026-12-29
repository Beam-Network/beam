package dispatch

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

type countingStore struct {
	Store
	mu     sync.Mutex
	puts   []State
	stages int
}

func (s *countingStore) Put(record Record) error {
	s.mu.Lock()
	s.puts = append(s.puts, record.State)
	s.mu.Unlock()
	return s.Store.Put(record)
}

func (s *countingStore) Stage(record Record) error {
	s.mu.Lock()
	s.stages++
	s.mu.Unlock()
	return s.Store.Stage(record)
}

func TestDispatchSavesDurablyOnlyAtCommitAndProgressStaysInMemory(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	store := &countingStore{Store: NewMemoryStore()}
	service := newTestService(t, now, control, store)
	dispatched, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "event", Spec: testSpec(now)})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 1 || store.puts[0] != StateCommitted || store.stages != 3 {
		t.Fatalf("durable saves=%v staged=%d, want one committed save after three staged states", store.puts, store.stages)
	}
	if err := service.HandleProgress(dispatched.WorkerID, domain.Progress{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateRunning,
		ObservedAt: now}); err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 1 {
		t.Fatalf("progress saved durably: %v", store.puts)
	}
	record, ok := store.Get("workload-1/attempt-1")
	if !ok || record.State != StateRunning || record.Progress == nil {
		t.Fatalf("progress is not visible: %+v", record)
	}
}
