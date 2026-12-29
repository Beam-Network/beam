package roomworkload

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type sessionControl struct {
	immediateControl
	gone    map[string]bool
	cancels []string
}

func (c *sessionControl) Connected(workerID string) bool { return !c.gone[workerID] }
func (c *sessionControl) Cancel(_ context.Context, workerID, workloadID, attemptID string) error {
	if c.gone[workerID] {
		return fmt.Errorf("worker %s has no active WCP session", workerID)
	}
	c.cancels = append(c.cancels, workerID+" "+workloadID+"/"+attemptID)
	return nil
}

func TestCoreCancelOfAnUnreachableWorkerStopsItsResumedAttempt(t *testing.T) {
	now := time.Now().UTC()
	control := &sessionControl{gone: map[string]bool{"worker-1": true}}
	dispatchStore := dispatch.NewMemoryStore()
	dispatcher := testDispatcher(t, now, control, dispatchStore)
	spec := domain.Spec{WorkloadID: "mwl_msn_x_sfu-1_g4", AttemptID: "epoch-1-attempt-1"}
	if err := dispatchStore.Put(dispatch.Record{Source: dispatch.SourceRoomMedia, ExternalID: "definition-1/unit-1",
		WorkloadKey: spec.Key(), WorkerID: "worker-1", State: dispatch.StateRunning, Spec: spec, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore[string, string, string, string, string, string]()
	if err := store.Put(Record[string, string, string, string, string, string]{
		Definition: RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1"},
		Attempts: map[string]RoomAttempt[string, string, string, string, string]{
			"unit-1": {State: AttemptDispatched, WorkloadKey: spec.Key()},
		},
	}); err != nil {
		t.Fatal(err)
	}
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, stringStrategy{})
	if err != nil {
		t.Fatal(err)
	}

	if err := service.Cancel(context.Background(), "definition-1", "cancelled by BeamCore"); err != nil {
		t.Fatalf("a cancel BeamCore sent must not fail for an unreachable Worker: %v", err)
	}
	if record, _ := store.Get("definition-1"); record.Lifecycle != "cancelled" || record.Attempts["unit-1"].State != AttemptCancelled {
		t.Fatalf("attempt not cancelled: %+v", record)
	}
	if record, _ := dispatcher.Record(spec.Key()); record.State != dispatch.StateCancelled {
		t.Fatalf("dispatch record still %s: the Worker would resume it", record.State)
	}

	delete(control.gone, "worker-1")
	resumed := domain.Progress{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, State: domain.StateRunning, ObservedAt: now}
	if err := dispatcher.HandleProgressContext(context.Background(), "worker-1", resumed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(control.cancels, []string{"worker-1 " + spec.Key()}) {
		t.Fatalf("cancels %v", control.cancels)
	}
	if record, _ := dispatcher.Record(spec.Key()); record.State != dispatch.StateCancelled || record.Progress != nil {
		t.Fatalf("the resumed attempt's progress was taken: %+v", record)
	}
}

func TestWithheldAttemptIsCancelledEvenWhenItsWorkerIsGone(t *testing.T) {
	for _, keepRunning := range []bool{false, true} {
		now := time.Now().UTC()
		control := &sessionControl{gone: map[string]bool{"worker-1": true}}
		dispatchStore := dispatch.NewMemoryStore()
		dispatcher := testDispatcher(t, now, control, dispatchStore)
		spec := domain.Spec{WorkloadID: "mwl_msn_x_package-1_g3", AttemptID: "epoch-1-attempt-1"}
		if err := dispatchStore.Put(dispatch.Record{Source: dispatch.SourceRoomMedia, ExternalID: "definition-1/unit-1",
			WorkloadKey: spec.Key(), WorkerID: "worker-1", State: dispatch.StateOffered, Spec: spec, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		store := NewMemoryStore[string, string, string, string, string, string]()
		record := Record[string, string, string, string, string, string]{
			Definition: RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1"},
			Attempts: map[string]RoomAttempt[string, string, string, string, string]{
				"unit-1": {State: AttemptPending, WorkerID: "worker-1", WorkloadKey: spec.Key()},
			},
		}
		if err := store.Put(record); err != nil {
			t.Fatal(err)
		}
		service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, stringStrategy{})
		if err != nil {
			t.Fatal(err)
		}
		refused := &RefreshRefused{Reason: "stale_attempt", KeepRunning: keepRunning}
		if err := service.withhold(context.Background(), record, "unit-1", record.Attempts["unit-1"], refused); err == nil {
			t.Fatal("a withheld attempt must report that it is not delivered again")
		}
		if keepRunning {
			if current, _ := dispatcher.Record(spec.Key()); current.State != dispatch.StateOffered {
				t.Fatalf("a retired attempt was cancelled here: %s", current.State)
			}
			continue
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			if current, _ := dispatcher.Record(spec.Key()); current.State == dispatch.StateCancelled {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the withheld attempt's dispatch record was not cancelled while its Worker is gone")
			}
			time.Sleep(5 * time.Millisecond)
		}
		delete(control.gone, "worker-1")
		resumed := domain.Progress{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, State: domain.StateRunning, ObservedAt: now}
		if err := dispatcher.HandleProgressContext(context.Background(), "worker-1", resumed); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(control.cancels, []string{"worker-1 " + spec.Key()}) {
			t.Fatalf("cancels %v", control.cancels)
		}
	}
}
