package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type refusingControl struct {
	fakeControl
	refuse map[string]bool
}

func (c *refusingControl) Offer(ctx context.Context, workerID string, spec domain.Spec) (runtime.Decision, error) {
	decision, err := c.fakeControl.Offer(ctx, workerID, spec)
	if c.refuse[workerID] {
		decision.Accepted, decision.Reason = false, "insufficient resources"
	}
	return decision, err
}

func dispatchAttempt(t *testing.T, service *Service, now time.Time, attempt string) Record {
	t.Helper()
	spec := testSpec(now)
	spec.AttemptID = attempt
	record, _ := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "studio-" + attempt, Spec: spec})
	return record
}

func TestDispatchSpreadsPlacementsBetweenReports(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	service := twoWorkerService(t, now, control)
	for _, attempt := range []string{"attempt-1", "attempt-2"} {
		dispatchAttempt(t, service, now, attempt)
	}
	if len(control.offeredTo) != 2 || control.offeredTo[0] == control.offeredTo[1] {
		t.Fatalf("back-to-back placements went to %v", control.offeredTo)
	}
}

func TestDispatchReleasesRefusedPlacement(t *testing.T) {
	now := time.Now().UTC()
	control := &refusingControl{fakeControl: fakeControl{connected: true}, refuse: map[string]bool{"worker-1": true}}
	service := twoWorkerService(t, now, control)
	if record := dispatchAttempt(t, service, now, "attempt-1"); record.State != StateRejected {
		t.Fatalf("refused offer state = %s", record.State)
	}
	control.refuse = nil
	if record := dispatchAttempt(t, service, now, "attempt-2"); record.WorkerID != "worker-1" {
		t.Fatalf("a refused placement still counted against worker-1; placed on %s", record.WorkerID)
	}
}
