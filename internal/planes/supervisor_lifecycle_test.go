package planes

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupervisorRunContextEndsWithTheRun(t *testing.T) {
	clock := newFakeClock()
	var mu sync.Mutex
	var contexts []context.Context
	var leftovers []bool
	var previousGone chan struct{}
	plane := Plane{Descriptor: Descriptor{Name: "media"}, Run: func(ctx context.Context, handle *Handle) error {
		mu.Lock()
		contexts = append(contexts, ctx)
		if previousGone != nil {
			select {
			case <-previousGone:
				leftovers = append(leftovers, false)
			case <-time.After(time.Second):
				leftovers = append(leftovers, true)
			}
		}
		gone := make(chan struct{})
		previousGone = gone
		mu.Unlock()
		go func() {
			<-ctx.Done()
			close(gone)
		}()
		return errors.New("bind: address already in use")
	}}
	s := startSupervisor(t, Config{Clock: clock, Logf: quiet}, plane)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(clock.nextAfter(t))
	clock.Advance(clock.nextAfter(t))
	waitState(t, s, "media", StateQuarantined)
	mu.Lock()
	defer mu.Unlock()
	if len(contexts) != 3 || len(leftovers) != 2 || leftovers[0] || leftovers[1] {
		t.Fatalf("%d runs, previous run still alive at restart: %v", len(contexts), leftovers)
	}
	for index, ctx := range contexts {
		if ctx.Err() == nil {
			t.Fatalf("run %d: its context outlived the quarantine", index+1)
		}
	}
}

func TestSupervisorRunContextEndsAfterDrain(t *testing.T) {
	contexts := make(chan context.Context, 1)
	plane := Plane{Descriptor: Descriptor{Name: "media"}, Run: func(ctx context.Context, handle *Handle) error {
		contexts <- ctx
		handle.Ready()
		<-handle.Draining()
		return nil
	}}
	s := startSupervisor(t, Config{Clock: newFakeClock(), Logf: quiet}, plane)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	ctx := <-contexts
	waitState(t, s, "media", StateReady)
	if err := s.Drain(context.Background(), "media"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the run's context outlived a clean drain")
	}
}

func TestSupervisorRequirementsRunWithoutLock(t *testing.T) {
	var s *Supervisor
	var checks atomic.Int32
	plane := servePlane("rooms")
	plane.Requirements = []Requirement{{Name: "media is ready", Check: func() error {
		checks.Add(1)
		if status, _ := s.Status("media"); status.State != StateReady {
			return errors.New("media is " + string(status.State))
		}
		_ = s.Snapshot()
		_ = s.ReadyCapabilities()
		return nil
	}}}
	s = startSupervisor(t, Config{Clock: newFakeClock(), Logf: quiet}, servePlane("media"), plane)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateReady)
	done := make(chan error, 1)
	go func() { done <- s.Enable("rooms") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Enable deadlocked: a requirement ran under the supervisor's lock")
	}
	if got := checks.Load(); got != 1 {
		t.Fatalf("the requirement ran %d times", got)
	}
}

func TestSupervisorEnableAllWithRunningPlanes(t *testing.T) {
	transfer := servePlane("transfer", "transfer.multipart")
	transfer.Listeners = []Listener{{Name: "direct", Network: "tcp", Address: ":7443"}}
	rooms := servePlane("rooms", "room.message")
	rooms.DependsOn = []string{"transfer"}
	clash := servePlane("clash", "transfer.multipart")
	clash.Listeners = []Listener{{Name: "direct", Network: "tcp", Address: "127.0.0.1:7443"}}
	var flips atomic.Int32
	flaky := servePlane("flaky")
	flaky.Requirements = []Requirement{{Name: "--flaky", Check: func() error {
		if flips.Add(1) > 1 {
			return errors.New("no longer holds")
		}
		return nil
	}}}
	media := servePlane("media")
	s := startSupervisor(t, Config{Clock: newFakeClock(), Logf: quiet}, transfer, rooms, clash, media, flaky)
	if err := s.Enable("transfer"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "transfer", StateReady)

	if err := s.EnableAll("rooms"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "rooms", StateReady)

	err := s.EnableAll("clash")
	var validation *ValidationError
	if !errors.As(err, &validation) || len(validation.Failures) != 2 || validation.Failures[0].Plane != "clash" {
		t.Fatalf("collision with a running plane: %v", err)
	}

	if err := s.EnableAll("media", "flaky"); err == nil || !strings.Contains(err.Error(), "no longer holds") {
		t.Fatalf("partial EnableAll: %v", err)
	}
	for _, name := range []string{"media", "flaky", "clash"} {
		if status, _ := s.Status(name); status.State != StateDisabled {
			t.Fatalf("%s is %s after a failed EnableAll", name, status.State)
		}
	}
}

func TestSupervisorStoppedRefusesDisable(t *testing.T) {
	clock := newFakeClock()
	var log changeLog
	failing := Plane{Descriptor: Descriptor{Name: "media"}, Run: func(context.Context, *Handle) error {
		return errors.New("boom")
	}}
	s := startSupervisor(t, Config{Clock: clock, QuarantineCrashes: 1, OnChange: log.add, Logf: quiet}, failing)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateQuarantined)
	s.Stop()
	reported := len(log.all())
	if err := s.Disable(context.Background(), "media"); !errors.Is(err, ErrStopped) {
		t.Fatalf("disable after stop: %v", err)
	}
	if err := s.Drain(context.Background(), "media"); !errors.Is(err, ErrStopped) {
		t.Fatalf("drain after stop: %v", err)
	}
	if status, _ := s.Status("media"); status.State != StateQuarantined || len(log.all()) != reported {
		t.Fatalf("a change after stop: %+v", status)
	}
}

func TestSupervisorEnableAllIgnoresRunningPlanesDependencies(t *testing.T) {
	crash := make(chan struct{})
	base := Plane{Descriptor: Descriptor{Name: "base"}, Run: func(ctx context.Context, handle *Handle) error {
		handle.Ready()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-crash:
			return errors.New("boom")
		}
	}}
	top := servePlane("top")
	top.DependsOn = []string{"base"}
	media := servePlane("media")
	s := startSupervisor(t, Config{Clock: newFakeClock(), QuarantineCrashes: 1, Logf: quiet}, base, top, media)
	if err := s.EnableAll("base", "top"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "top", StateReady)
	close(crash)
	waitState(t, s, "base", StateQuarantined)
	if err := s.EnableAll("media"); err != nil {
		t.Fatalf("EnableAll of an unrelated plane: %v", err)
	}
	waitState(t, s, "media", StateReady)
	if err := s.EnableAll("top"); err != nil {
		t.Fatalf("EnableAll of a running plane: %v", err)
	}
}
