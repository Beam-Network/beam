package dispatch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

type callbackSink struct {
	call func(context.Context, Record) error
}

func (s callbackSink) DeliverResult(ctx context.Context, record Record, _ domain.Result) error {
	return s.call(ctx, record)
}
func (s callbackSink) DeliverProgress(ctx context.Context, record Record, _ domain.Progress) error {
	return s.call(ctx, record)
}

func TestCallbacksPermitDispatchReplayAndPreserveCancellation(t *testing.T) {
	for _, event := range []string{"progress", "result"} {
		t.Run(event, func(t *testing.T) {
			now := time.Now().UTC()
			service := newTestService(t, now, &fakeControl{connected: true}, NewMemoryStore())
			request := DispatchRequest{Source: SourceStudio, ExternalID: "event", Spec: testSpec(now)}
			record, err := service.Dispatch(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			service.RegisterSink(SourceStudio, callbackSink{call: func(ctx context.Context, current Record) error {

				if _, err := service.Dispatch(ctx, request); err != nil {
					return err
				}
				return service.CancelWorkload(ctx, current.WorkloadKey, "cancel during callback")
			}})
			done := make(chan error, 1)
			go func() {
				switch event {
				case "progress":
					done <- service.HandleProgress(record.WorkerID, domain.Progress{WorkloadID: record.Spec.WorkloadID, AttemptID: record.Spec.AttemptID})
				case "result":
					done <- service.HandleResult(context.Background(), domain.Result{
						WorkloadID: record.Spec.WorkloadID, AttemptID: record.Spec.AttemptID, State: domain.StateCompleted})
				}
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("upstream callback deadlocked dispatch replay")
			}
			current, _ := service.Record(record.WorkloadKey)
			if event == "result" {
				if current.State != StateCompleted || !current.UpstreamDelivered {
					t.Fatal("terminal acknowledgement was lost")
				}
			} else if current.State != StateCancelled {
				t.Fatal("callback acknowledgement overwrote concurrent cancellation")
			}
		})
	}
}

func TestConcurrentResultReplayDeliversOnce(t *testing.T) {
	now := time.Now().UTC()
	service := newTestService(t, now, &fakeControl{connected: true}, NewMemoryStore())
	record, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "event", Spec: testSpec(now)})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	service.RegisterSink(SourceStudio, callbackSink{call: func(context.Context, Record) error { calls.Add(1); return nil }})
	result := domain.Result{WorkloadID: record.Spec.WorkloadID, AttemptID: record.Spec.AttemptID, State: domain.StateCompleted}
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := service.HandleResult(context.Background(), result); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if calls.Load() != 1 {
		t.Fatalf("delivered %d duplicate callbacks", calls.Load())
	}
}
