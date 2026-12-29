package planes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSupervisorDrainWithinUsesItsOwnTimeout(t *testing.T) {
	clock := newFakeClock()
	plane := Plane{Descriptor: Descriptor{Name: "media"}, Run: func(ctx context.Context, handle *Handle) error {
		handle.Ready()
		<-ctx.Done()
		return ctx.Err()
	}}
	s := startSupervisor(t, Config{Clock: clock, Logf: quiet, DrainTimeout: time.Minute}, plane)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateReady)
	done := make(chan error, 1)
	go func() { done <- s.DrainWithin(context.Background(), "media", time.Hour) }()
	waitState(t, s, "media", StateDraining)
	for {
		if delay := clock.nextAfter(t); delay == time.Hour {
			break
		}
	}
	clock.Advance(time.Minute)
	select {
	case err := <-done:
		t.Fatalf("the drain ended at the configured timeout: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	clock.Advance(time.Hour)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not end at its own timeout")
	}
	if status := waitState(t, s, "media", StateDisabled); status.Reason != ReasonDrained {
		t.Fatalf("drained plane: %+v", status)
	}
}

type drainingPlane struct {
	runs          chan bool
	crash, finish chan struct{}
}

func newDrainingPlane() *drainingPlane {
	return &drainingPlane{runs: make(chan bool, 16), crash: make(chan struct{}, 16), finish: make(chan struct{}, 16)}
}

func (p *drainingPlane) plane() Plane {
	return Plane{Descriptor: Descriptor{Name: "media"}, Run: func(ctx context.Context, handle *Handle) error {
		handle.Ready()
		select {
		case <-handle.Draining():
			p.runs <- true
		default:
			p.runs <- false
		}
		select {
		case <-p.crash:
			return errors.New("crashed on purpose")
		case <-ctx.Done():
			return ctx.Err()
		case <-handle.Draining():
		}
		select {
		case <-p.crash:
			return errors.New("crashed while draining")
		case <-p.finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
}

func (p *drainingPlane) nextRun(t *testing.T) bool {
	t.Helper()
	select {
	case draining := <-p.runs:
		return draining
	case <-time.After(5 * time.Second):
		t.Fatal("the plane did not run")
		return false
	}
}

func TestSupervisorDrainRestartsACrashedPlaneDraining(t *testing.T) {
	clock := newFakeClock()
	plane := newDrainingPlane()
	s := startSupervisor(t, Config{Clock: clock, Logf: quiet, MinBackoff: time.Second, MaxBackoff: time.Second, RestartToDrain: true}, plane.plane())
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	if plane.nextRun(t) {
		t.Fatal("the first run started draining")
	}
	plane.crash <- struct{}{}
	waitState(t, s, "media", StateCrashed)
	drained := make(chan error, 1)
	go func() { drained <- s.DrainWithin(context.Background(), "media", time.Hour) }()
	waitState(t, s, "media", StateDraining)
	for clock.nextAfter(t) != time.Second {
	}
	clock.Advance(time.Second)
	if !plane.nextRun(t) {
		t.Fatal("the plane restarted without its drain")
	}
	if status, _ := s.Status("media"); status.State != StateDraining || status.Restarts != 1 {
		t.Fatalf("restarted to drain: %+v", status)
	}
	plane.crash <- struct{}{}
	for clock.nextAfter(t) != time.Second {
	}
	clock.Advance(time.Second)
	if !plane.nextRun(t) {
		t.Fatal("a crash while draining lost the drain")
	}
	if status, _ := s.Status("media"); status.State != StateDraining || !strings.Contains(status.LastError, "while draining") {
		t.Fatalf("after a crash while draining: %+v", status)
	}
	plane.finish <- struct{}{}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not end")
	}
	if status := waitState(t, s, "media", StateDisabled); status.Reason != ReasonDrained {
		t.Fatalf("drained: %+v", status)
	}
}

func TestSupervisorDrainOfAQuarantinedPlaneAndADrainsOwnTimeout(t *testing.T) {
	clock := newFakeClock()
	plane := newDrainingPlane()
	s := startSupervisor(t, Config{Clock: clock, Logf: quiet, QuarantineCrashes: 1}, plane.plane())
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	plane.nextRun(t)
	plane.crash <- struct{}{}
	waitState(t, s, "media", StateQuarantined)
	if err := s.Drain(context.Background(), "media"); err != nil {
		t.Fatal(err)
	}
	if status := waitState(t, s, "media", StateDisabled); status.Reason != ReasonDrained {
		t.Fatalf("a drained quarantined plane: %+v", status)
	}

	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	plane.nextRun(t)
	waitState(t, s, "media", StateReady)
	first := make(chan error, 1)
	go func() { first <- s.DrainWithin(context.Background(), "media", time.Minute) }()
	waitState(t, s, "media", StateDraining)
	for clock.nextAfter(t) != time.Minute {
	}

	second := make(chan error, 1)
	go func() { second <- s.DrainWithin(context.Background(), "media", time.Hour) }()
	for clock.nextAfter(t) != time.Hour {
	}
	clock.Advance(2 * time.Minute)
	select {
	case err := <-first:
		t.Fatalf("the first drain's timeout stopped the plane: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	clock.Advance(time.Hour)
	for _, drain := range []chan error{first, second} {
		select {
		case err := <-drain:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the second drain's timeout did not stop the plane")
		}
	}
	waitState(t, s, "media", StateDisabled)
}

func TestSupervisorDrainStopsACrashedPlaneByDefault(t *testing.T) {
	clock := newFakeClock()
	plane := newDrainingPlane()
	s := startSupervisor(t, Config{Clock: clock, Logf: quiet, MinBackoff: time.Second, MaxBackoff: time.Second}, plane.plane())
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	plane.nextRun(t)
	plane.crash <- struct{}{}
	waitState(t, s, "media", StateCrashed)
	if err := s.Drain(context.Background(), "media"); err != nil {
		t.Fatal(err)
	}
	if status := waitState(t, s, "media", StateDisabled); status.Reason != ReasonDrained {
		t.Fatalf("a drained crashed plane: %+v", status)
	}
	clock.Advance(time.Hour)
	select {
	case <-plane.runs:
		t.Fatal("a drained crashed plane ran again")
	case <-time.After(100 * time.Millisecond):
	}
}
