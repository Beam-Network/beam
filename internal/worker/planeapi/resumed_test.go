package planeapi

import (
	"context"
	"errors"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

type resumedHandler struct{}

func (resumedHandler) Kind() domain.Kind          { return domain.KindRunSeat }
func (resumedHandler) Validate(domain.Spec) error { return errors.New("refused as a new offer") }
func (resumedHandler) ValidateResumed(context.Context, domain.Spec) error {
	return nil
}
func (resumedHandler) Execute(context.Context, domain.Spec) (domain.Result, error) {
	return domain.Result{Outputs: map[string]string{"ran": "yes"}}, nil
}

func TestResumedExecutionsValidateApart(t *testing.T) {
	spec := domain.Spec{WorkloadID: "wl", AttemptID: "at", Kind: domain.KindRunSeat}
	var events []Event
	emit := func(event Event) error {
		events = append(events, event)
		return nil
	}
	if err := Execute(context.Background(), resumedHandler{}, Request{Spec: spec}, emit); err == nil {
		t.Fatal("a new execution was not validated by Validate")
	}
	events = nil
	if err := Execute(context.Background(), resumedHandler{}, Request{Spec: spec, Resumed: true}, emit); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Result == nil || events[0].Result.Outputs["ran"] != "yes" {
		t.Fatalf("resumed execution events %+v", events)
	}
}
