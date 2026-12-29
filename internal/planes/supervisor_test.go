package planes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupervisorReadyIsExplicit(t *testing.T) {
	ready := make(chan struct{})
	var log changeLog
	media := Plane{Descriptor: Descriptor{Name: "media", Capabilities: []string{"room.media.sfu", "room.media"}},
		Run: func(ctx context.Context, handle *Handle) error {
			<-ready
			handle.Ready()
			handle.Ready()
			<-ctx.Done()
			return ctx.Err()
		}}
	s := startSupervisor(t, Config{Clock: newFakeClock(), OnChange: log.add, Logf: quiet}, media, servePlane("transfer", "transfer.multipart"))
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	if err := s.Enable("media"); err != nil {
		t.Fatal("enabling a running plane", err)
	}
	waitState(t, s, "media", StateStarting)
	if got := s.ReadyCapabilities(); len(got) != 0 {
		t.Fatalf("a starting plane advertised %v", got)
	}
	close(ready)
	waitState(t, s, "media", StateReady)
	if got := s.ReadyCapabilities(); !slices.Equal(got, []string{"room.media", "room.media.sfu"}) {
		t.Fatalf("ready capabilities %v", got)
	}
	if err := s.Disable(context.Background(), "media"); err != nil {
		t.Fatal(err)
	}
	status := waitState(t, s, "media", StateDisabled)
	if status.Reason != ReasonDisabled || status.LastError != "" {
		t.Fatalf("status after disable: %+v", status)
	}
	s.Stop()
	changes := log.all()
	var path []string
	for _, change := range changes {
		path = append(path, string(change.From)+">"+string(change.To))
	}
	if want := []string{"disabled>starting", "starting>ready", "ready>disabled"}; !slices.Equal(path, want) {
		t.Fatalf("changes %v, want %v", path, want)
	}
	if !slices.Equal(changes[1].Capabilities, []string{"room.media", "room.media.sfu"}) || len(changes[2].Capabilities) != 0 {
		t.Fatalf("capabilities in the changes: %v, %v", changes[1].Capabilities, changes[2].Capabilities)
	}
}

func TestSupervisorRestartsWithBackoff(t *testing.T) {
	clock := newFakeClock()
	var runs atomic.Int32
	flaky := Plane{Descriptor: Descriptor{Name: "rooms"}, Run: func(ctx context.Context, handle *Handle) error {
		switch runs.Add(1) % 3 {
		case 1:
			return errors.New("listener closed")
		case 2:
			panic("nil map")
		}
		return nil
	}}
	s := startSupervisor(t, Config{Clock: clock, QuarantineCrashes: 100, Logf: quiet}, flaky)
	if err := s.Enable("rooms"); err != nil {
		t.Fatal(err)
	}
	var delays []time.Duration
	for range 7 {
		delays = append(delays, clock.nextAfter(t))
		clock.Advance(delays[len(delays)-1])
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}
	if !slices.Equal(delays, want) {
		t.Fatalf("backoff %v, want %v", delays, want)
	}
	status, _ := s.Status("rooms")
	if status.Restarts < 6 {
		t.Fatalf("restarts %d", status.Restarts)
	}
}

func TestSupervisorReportsCrashReasons(t *testing.T) {
	for _, test := range []struct {
		name string
		run  RunFunc
		want string
	}{
		{"error", func(context.Context, *Handle) error { return errors.New("listener closed") }, "listener closed"},
		{"unasked exit", func(context.Context, *Handle) error { return nil }, "exited without being asked to stop"},
		{"panic", func(context.Context, *Handle) error { panic("nil map") }, "panic: nil map"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := newFakeClock()
			s := startSupervisor(t, Config{Clock: clock, Logf: quiet}, Plane{Descriptor: Descriptor{Name: "rooms"}, Run: test.run})
			if err := s.Enable("rooms"); err != nil {
				t.Fatal(err)
			}
			status := waitState(t, s, "rooms", StateCrashed)
			if status.LastError != test.want || status.Reason != test.want || status.RecentCrashes != 1 {
				t.Fatalf("status %+v", status)
			}
		})
	}
}

func TestSupervisorQuarantine(t *testing.T) {
	clock := newFakeClock()
	var log changeLog
	var runs atomic.Int32
	failing := Plane{Descriptor: Descriptor{Name: "media"}, Run: func(context.Context, *Handle) error {
		runs.Add(1)
		return errors.New("bind: address already in use")
	}}
	s := startSupervisor(t, Config{Clock: clock, OnChange: log.add, Logf: quiet}, failing, servePlane("transfer"))
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(clock.nextAfter(t))
	clock.Advance(clock.nextAfter(t))
	status := waitState(t, s, "media", StateQuarantined)
	if !strings.Contains(status.Reason, "3 crashes within 10m0s") || status.RecentCrashes != 3 || runs.Load() != 3 {
		t.Fatalf("quarantined status %+v after %d runs", status, runs.Load())
	}

	clock.Advance(time.Hour)
	select {
	case d := <-clock.calls:
		t.Fatalf("a quarantined plane scheduled a restart in %s", d)
	case <-time.After(20 * time.Millisecond):
	}

	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	status = waitState(t, s, "media", StateCrashed)
	if status.RecentCrashes != 1 || status.Restarts != 0 {
		t.Fatalf("released plane %+v", status)
	}

	if err := s.Disable(context.Background(), "media"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateDisabled)
}

func TestSupervisorCrashWindow(t *testing.T) {
	clock := newFakeClock()
	failing := Plane{Descriptor: Descriptor{Name: "media"}, Run: func(context.Context, *Handle) error {
		return errors.New("boom")
	}}
	s := startSupervisor(t, Config{Clock: clock, QuarantineCrashes: 2, QuarantineWindow: time.Minute,
		MinBackoff: 2 * time.Minute, MaxBackoff: 2 * time.Minute, Logf: quiet}, failing)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		clock.Advance(clock.nextAfter(t))
	}
	clock.nextAfter(t)
	status := waitState(t, s, "media", StateCrashed)
	if status.RecentCrashes != 1 || status.Restarts != 3 {
		t.Fatalf("status %+v", status)
	}
}

func TestSupervisorBackoffResetsAfterStableRun(t *testing.T) {
	clock := newFakeClock()
	stop := make(chan struct{}, 8)
	plane := Plane{Descriptor: Descriptor{Name: "rooms"}, Run: func(ctx context.Context, handle *Handle) error {
		handle.Ready()
		select {
		case <-stop:
			return errors.New("lost")
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	s := startSupervisor(t, Config{Clock: clock, QuarantineCrashes: 100, Logf: quiet}, plane)
	if err := s.Enable("rooms"); err != nil {
		t.Fatal(err)
	}
	crash := func(servedFor time.Duration) time.Duration {
		t.Helper()
		waitState(t, s, "rooms", StateReady)
		clock.Advance(servedFor)
		stop <- struct{}{}
		delay := clock.nextAfter(t)
		clock.Advance(delay)
		return delay
	}
	if got := []time.Duration{crash(0), crash(0), crash(30 * time.Second)}; !slices.Equal(got, []time.Duration{time.Second, 2 * time.Second, time.Second}) {
		t.Fatalf("backoff %v", got)
	}
}

func TestSupervisorDrain(t *testing.T) {
	clock := newFakeClock()
	var log changeLog
	stubborn := Plane{Descriptor: Descriptor{Name: "compute"}, Run: func(ctx context.Context, handle *Handle) error {
		handle.Ready()
		<-ctx.Done()
		return ctx.Err()
	}}
	s := startSupervisor(t, Config{Clock: clock, OnChange: log.add, DrainTimeout: time.Minute, Logf: quiet},
		servePlane("media", "room.media"), stubborn)
	if err := s.EnableAll("media", "compute"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateReady)
	waitState(t, s, "compute", StateReady)

	if err := s.Drain(context.Background(), "media"); err != nil {
		t.Fatal(err)
	}
	if status := waitState(t, s, "media", StateDisabled); status.Reason != ReasonDrained {
		t.Fatalf("drained status %+v", status)
	}
	clock.nextAfter(t)

	drained := make(chan error, 1)
	go func() { drained <- s.Drain(context.Background(), "compute") }()
	waitState(t, s, "compute", StateDraining)
	if delay := clock.nextAfter(t); delay != time.Minute {
		t.Fatalf("drain timeout %s", delay)
	}
	select {
	case err := <-drained:
		t.Fatalf("drain returned before its timeout: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	clock.Advance(time.Minute)
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if status := waitState(t, s, "compute", StateDisabled); status.Reason != ReasonDrained || status.LastError != "" {
		t.Fatalf("status after the drain timeout %+v", status)
	}

	if err := s.Drain(context.Background(), "compute"); err != nil {
		t.Fatal(err)
	}
	if err := s.Enable("compute"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "compute", StateReady)
}

func TestSupervisorDependencies(t *testing.T) {
	clock := newFakeClock()
	gate := make(chan struct{})
	transfer := Plane{Descriptor: Descriptor{Name: "transfer"}, Run: func(ctx context.Context, handle *Handle) error {
		<-gate
		handle.Ready()
		<-ctx.Done()
		return ctx.Err()
	}}
	var started atomic.Bool
	rooms := Plane{Descriptor: Descriptor{Name: "rooms", DependsOn: []string{"transfer"}}, Run: func(ctx context.Context, handle *Handle) error {
		started.Store(true)
		handle.Ready()
		<-ctx.Done()
		return ctx.Err()
	}}
	s := startSupervisor(t, Config{Clock: clock, Logf: quiet}, rooms, transfer)
	if err := s.Enable("rooms"); err == nil || !strings.Contains(err.Error(), "transfer, which is not enabled") {
		t.Fatalf("enable without its dependency: %v", err)
	}
	if err := s.EnableAll("rooms"); err == nil {
		t.Fatal("EnableAll without the dependency passed")
	}
	if err := s.EnableAll("rooms", "transfer"); err != nil {
		t.Fatal(err)
	}
	status := waitState(t, s, "rooms", StateStarting)
	time.Sleep(10 * time.Millisecond)
	if started.Load() {
		t.Fatal("rooms ran before transfer was ready")
	}
	for deadline := time.Now().Add(5 * time.Second); status.Reason != "waiting for transfer"; status, _ = s.Status("rooms") {
		if time.Now().After(deadline) {
			t.Fatalf("reason %q", status.Reason)
		}
		time.Sleep(time.Millisecond)
	}
	close(gate)
	waitState(t, s, "rooms", StateReady)
	for _, stop := range []func() error{
		func() error { return s.Disable(context.Background(), "transfer") },
		func() error { return s.Drain(context.Background(), "transfer") },
	} {
		if err := stop(); err == nil || !strings.Contains(err.Error(), "needed by rooms") {
			t.Fatalf("stopping a needed plane: %v", err)
		}
	}
	if err := s.Disable(context.Background(), "rooms"); err != nil {
		t.Fatal(err)
	}
	if err := s.Disable(context.Background(), "transfer"); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorEnableConflicts(t *testing.T) {
	holds := true
	media := servePlane("media", "room.media")
	media.Listeners = []Listener{{Name: "https", Network: "tcp", Address: ":8443"}}
	legacy := servePlane("legacy-media", "room.media")
	legacy.Listeners = []Listener{{Name: "whip", Network: "tcp", Address: "127.0.0.1:8443"}}
	gated := servePlane("gated")
	gated.Requirements = []Requirement{{Name: "--gate", Check: func() error {
		if holds {
			return nil
		}
		return errors.New("--gate is off")
	}}}
	s := startSupervisor(t, Config{Clock: newFakeClock(), Logf: quiet}, media, legacy, gated)
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	err := s.Enable("legacy-media")
	var validation *ValidationError
	if !errors.As(err, &validation) || len(validation.Failures) != 2 ||
		validation.Failures[0].Kind != FailureListener || validation.Failures[1].Kind != FailureCapability {
		t.Fatalf("conflicting enable: %v", err)
	}
	holds = false
	if err := s.Enable("gated"); err == nil || !strings.Contains(err.Error(), "--gate: --gate is off") {
		t.Fatalf("enable with a failing requirement: %v", err)
	}
	if status, _ := s.Status("gated"); status.State != StateDisabled {
		t.Fatalf("gated is %s", status.State)
	}
	if err := s.Enable("nobody"); err == nil {
		t.Fatal("enabled an unknown plane")
	}
}

func TestSupervisorStop(t *testing.T) {
	var log changeLog
	s, err := NewSupervisor(Config{Clock: newFakeClock(), OnChange: log.add, Logf: quiet}, servePlane("media"), servePlane("rooms"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Enable("media"); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("enable before start: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err == nil {
		t.Fatal("started twice")
	}
	if err := s.EnableAll("media", "rooms"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateReady)
	waitState(t, s, "rooms", StateReady)
	cancel()
	s.Stop()
	for _, status := range s.Snapshot() {
		if status.State != StateDisabled || status.Reason != ReasonSupervisorStopped {
			t.Fatalf("after stop: %+v", status)
		}
	}
	if err := s.Enable("media"); !errors.Is(err, ErrStopped) {
		t.Fatalf("enable after stop: %v", err)
	}
	if got := log.all(); len(got) != 6 || got[5].To != StateDisabled {
		t.Fatalf("changes %+v", got)
	}
}

func TestSupervisorCallbackReentry(t *testing.T) {
	var s *Supervisor
	seen := make(chan Status, 16)
	config := Config{Clock: newFakeClock(), Logf: quiet, OnChange: func(change Change) {
		status, _ := s.Status(change.Plane)
		seen <- status
		if change.To == StateReady {
			_ = s.Disable(context.Background(), change.Plane)
			panic("callback bug")
		}
	}}
	s = startSupervisor(t, config, servePlane("media"))
	if err := s.Enable("media"); err != nil {
		t.Fatal(err)
	}
	waitState(t, s, "media", StateDisabled)
	if len(seen) < 2 {
		t.Fatalf("%d changes seen", len(seen))
	}
}

func TestNewSupervisorRejectsBadPlanes(t *testing.T) {
	_, err := NewSupervisor(Config{}, Plane{Descriptor: Descriptor{Name: "media"}},
		servePlane("rooms"), servePlane("rooms"), Plane{Descriptor: Descriptor{Name: "x", DependsOn: []string{"ghost"}}, Run: servePlane("x").Run})
	if err == nil {
		t.Fatal("bad planes accepted")
	}
	for _, want := range []string{"media: no run function", "rooms: two planes", "x: depends on unknown plane ghost"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}
