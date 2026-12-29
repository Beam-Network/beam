package planeapi

import (
	"context"
	"errors"
	"fmt"

	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func Execute(ctx context.Context, handler runtime.Handler, request Request, emit func(Event) error) error {
	if handler == nil {
		return errors.New("subsystem handler is required")
	}
	if request.Spec.Kind != handler.Kind() {
		err := fmt.Errorf("subsystem %s cannot execute %s", handler.Kind(), request.Spec.Kind)
		_ = emit(Event{Type: EventError, Error: err.Error()})
		return err
	}
	validate := handler.Validate
	if resumed, ok := handler.(ResumedValidator); ok && request.Resumed {
		validate = func(spec domain.Spec) error { return resumed.ValidateResumed(ctx, spec) }
	}
	if err := validate(request.Spec); err != nil {
		_ = emit(Event{Type: EventError, Error: err.Error()})
		return err
	}
	initial := request.Checkpoint
	if initial == nil {
		initial = &domain.Checkpoint{WorkloadID: request.Spec.WorkloadID, AttemptID: request.Spec.AttemptID, Kind: request.Spec.Kind}
	}
	if request.Resumed {
		ctx = delivery.WithResumed(ctx)
	}
	executionContext := workloadprogress.WithReporter(ctx, func(progress map[string]string) {
		_ = emit(Event{Type: EventProgress, Progress: progress})
	})
	executionContext = workloadcheckpoint.WithManager(executionContext, initial, func(value domain.Checkpoint) error {
		return emit(Event{Type: EventCheckpoint, Checkpoint: &value})
	})
	result, err := handler.Execute(executionContext, request.Spec)
	if err != nil {
		return emit(Event{Type: EventResult, Result: &result, Error: err.Error()})
	}
	return emit(Event{Type: EventResult, Result: &result})
}

type ResumedValidator interface {
	ValidateResumed(ctx context.Context, spec domain.Spec) error
}

type Collector struct {
	Source string

	result *domain.Result
	err    error
	done   bool
}

func (c *Collector) Apply(ctx context.Context, event Event) error {
	source := c.Source
	if source == "" {
		source = "subsystem"
	}
	switch event.Type {
	case EventProgress:
		workloadprogress.Report(ctx, event.Progress)
	case EventCheckpoint:
		if event.Checkpoint == nil {
			return fmt.Errorf("%s emitted an empty checkpoint", source)
		}
		if err := workloadcheckpoint.Apply(ctx, *event.Checkpoint); err != nil {
			return err
		}
	case EventResult:
		if event.Result == nil {
			return fmt.Errorf("%s emitted an empty result", source)
		}
		copy := *event.Result
		c.result = &copy
		if event.Error != "" {
			c.err = errors.New(event.Error)
		}
		c.done = true
	case EventError:
		if event.Error == "" {
			return fmt.Errorf("%s emitted an unspecified error", source)
		}
		c.err = errors.New(event.Error)
		c.done = true
	default:
		return fmt.Errorf("unknown %s event %q", source, event.Type)
	}
	return nil
}

func (c *Collector) Done() bool { return c.done }

func (c *Collector) Outcome() (*domain.Result, error) { return c.result, c.err }
