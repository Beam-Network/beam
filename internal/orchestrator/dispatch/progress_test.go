package dispatch

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

type progressSink struct {
	fakeSink
	progress int
}

func (s *progressSink) DeliverProgress(context.Context, Record, domain.Progress) error {
	s.progress++
	return nil
}

func TestProgressOfAnEndedWorkloadCancelsItOnItsWorker(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	service := newTestService(t, now, control, NewMemoryStore())
	sink := &progressSink{}
	service.RegisterSink(SourceStudio, sink)
	record, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "seat", Spec: testSpec(now)})
	if err != nil || record.State != StateCommitted {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	closed := domain.Result{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateCancelled,
		ErrorCode: "cancelled", ErrorMessage: "stopped without its Worker: lease lost", CompletedAt: now}
	if err := service.HandleResult(context.Background(), closed); err != nil {
		t.Fatal(err)
	}
	resumed := domain.Progress{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateRunning, ObservedAt: now}
	if err := service.HandleProgressContext(context.Background(), "worker-1", resumed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(control.cancels, []string{"worker-1 workload-1/attempt-1"}) {
		t.Fatalf("cancels %v", control.cancels)
	}
	current, _ := service.Record("workload-1/attempt-1")
	if current.State != StateCancelled || current.Progress != nil || current.Result.ErrorMessage != closed.ErrorMessage || sink.progress != 0 {
		t.Fatalf("an ended record took the resumed workload's progress: %+v (sink %d)", current, sink.progress)
	}
}

func TestProgressOfAWorkloadNotHeldOnTheWorkerCancelsIt(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	service := newTestService(t, now, control, NewMemoryStore())
	sink := &progressSink{}
	service.RegisterSink(SourceStudio, sink)
	if _, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "seat", Spec: testSpec(now)}); err != nil {
		t.Fatal(err)
	}
	unknown := domain.Progress{WorkloadID: "forgotten", AttemptID: "attempt-1", State: domain.StateRunning, ObservedAt: now}
	if err := service.HandleProgressContext(context.Background(), "worker-1", unknown); err != nil {
		t.Fatal(err)
	}
	stray := domain.Progress{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateRunning, ObservedAt: now}
	if err := service.HandleProgressContext(context.Background(), "worker-2", stray); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(control.cancels, []string{"worker-1 forgotten/attempt-1", "worker-2 workload-1/attempt-1"}) {
		t.Fatalf("cancels %v", control.cancels)
	}
	if current, _ := service.Record("workload-1/attempt-1"); current.State != StateCommitted || current.Progress != nil || sink.progress != 0 {
		t.Fatalf("another Worker's progress changed the record: %+v (sink %d)", current, sink.progress)
	}
	if err := service.HandleProgressContext(context.Background(), "worker-1", stray); err != nil {
		t.Fatal(err)
	}
	if current, _ := service.Record("workload-1/attempt-1"); current.State != StateRunning || current.Progress == nil || sink.progress != 1 || len(control.cancels) != 2 {
		t.Fatalf("the assigned Worker's progress: %+v (sink %d, cancels %v)", current, sink.progress, control.cancels)
	}
}
