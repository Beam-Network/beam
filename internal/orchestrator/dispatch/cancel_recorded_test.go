package dispatch

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestCancelRecordedSurvivesAnUnreachableWorker(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	service := newTestService(t, now, control, NewMemoryStore())
	sink := &progressSink{}
	service.RegisterSink(SourceStudio, sink)
	record, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "seat", Spec: testSpec(now)})
	if err != nil || record.State != StateCommitted {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	control.cancelErr = errors.New("worker worker-1 has no active WCP session")
	if err := service.Cancel(context.Background(), record.WorkloadKey, "stop"); err == nil {
		t.Fatal("Cancel reported an undelivered cancel as done")
	}
	if current, _ := service.Record(record.WorkloadKey); current.State != StateCommitted {
		t.Fatalf("Cancel changed the record: %s", current.State)
	}
	if err := service.CancelRecorded(context.Background(), record.WorkloadKey, "cancelled by BeamCore"); err != nil {
		t.Fatal(err)
	}
	current, _ := service.Record(record.WorkloadKey)
	if current.State != StateCancelled || current.UpstreamError != "cancelled by BeamCore (not delivered to its Worker)" {
		t.Fatalf("record=%+v", current)
	}
	control.cancelErr = nil
	resumed := domain.Progress{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateRunning, ObservedAt: now}
	if err := service.HandleProgressContext(context.Background(), "worker-1", resumed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(control.cancels, []string{"worker-1 workload-1/attempt-1"}) || sink.progress != 0 {
		t.Fatalf("cancels %v, progress %d", control.cancels, sink.progress)
	}

	if err := service.CancelRecorded(context.Background(), record.WorkloadKey, "again"); err != nil {
		t.Fatal(err)
	}
	if err := service.CancelRecorded(context.Background(), "unknown/attempt", "x"); err == nil {
		t.Fatal("an unknown record must be refused")
	}
}
