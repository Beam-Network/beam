package planes

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

func (s *Supervisor) supervise(e *entry, life *lifetime) {
	defer close(life.done)
	defer life.cancel()
	backoff := s.config.MinBackoff
	for {
		if !s.waitDependencies(e, life) {
			s.mu.Lock()
			s.stoppedLocked(e, life, nil)
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		life.attempt++
		handle := &Handle{s: s, entry: e, life: life, attempt: life.attempt}
		s.mu.Unlock()

		runCtx, cancelRun := context.WithCancel(life.ctx)
		err := runPlane(runCtx, e.plane.Run, handle)
		cancelRun()

		s.mu.Lock()

		redrain := s.config.RestartToDrain && life.stop == ReasonDrained && err != nil && life.ctx.Err() == nil
		if (life.stop != "" && !redrain) || s.base.Err() != nil {
			s.stoppedLocked(e, life, err)
			s.mu.Unlock()
			return
		}
		now := s.config.Clock.Now()
		if !handle.readyAt.IsZero() && now.Sub(handle.readyAt) >= s.config.MaxBackoff {

			backoff = s.config.MinBackoff
		}
		var panicked *PanicError
		if errors.As(err, &panicked) {
			s.config.Logf("plane %s: %v\n%s", e.plane.Name, panicked, panicked.Stack)
		}
		e.lastError = crashReason(err)
		e.crashes = append(s.recentCrashesLocked(e), now)
		if redrain {
			if len(e.crashes) >= s.config.QuarantineCrashes {
				s.transitionLocked(e, StateDisabled, fmt.Sprintf("%s after %d crashes within %s, last: %s",
					ReasonDrained, len(e.crashes), s.config.QuarantineWindow, e.lastError))
				s.mu.Unlock()
				return
			}
		} else {
			s.transitionLocked(e, StateCrashed, e.lastError)
		}
		if !redrain && len(e.crashes) >= s.config.QuarantineCrashes {
			s.transitionLocked(e, StateQuarantined,
				fmt.Sprintf("%d crashes within %s, last: %s", len(e.crashes), s.config.QuarantineWindow, e.lastError))
			s.mu.Unlock()
			return
		}
		delay := backoff
		backoff = min(2*backoff, s.config.MaxBackoff)
		s.config.Logf("plane %s crashed (%s); restart in %s", e.plane.Name, e.lastError, delay)
		s.mu.Unlock()

		select {
		case <-s.config.Clock.After(delay):
		case <-life.ctx.Done():
		}
		s.mu.Lock()

		redrain = s.config.RestartToDrain && life.stop == ReasonDrained && life.ctx.Err() == nil
		if (life.stop != "" && !redrain) || s.base.Err() != nil {
			s.stoppedLocked(e, life, nil)
			s.mu.Unlock()
			return
		}
		e.restarts++
		if redrain {
			s.config.Logf("plane %s: restarts to finish its drain", e.plane.Name)
		} else {
			s.transitionLocked(e, StateStarting, "restart after crash")
		}
		s.mu.Unlock()
	}
}

func runPlane(ctx context.Context, run RunFunc, handle *Handle) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = &PanicError{Value: recovered, Stack: debug.Stack()}
		}
	}()
	return run(ctx, handle)
}

func crashReason(err error) string {
	if err == nil {
		return "exited without being asked to stop"
	}
	return err.Error()
}

func (s *Supervisor) waitDependencies(e *entry, life *lifetime) bool {
	for {
		s.mu.Lock()
		if s.config.RestartToDrain && life.stop == ReasonDrained && life.attempt > 0 && life.ctx.Err() == nil && s.base.Err() == nil {

			s.mu.Unlock()
			return true
		}
		if life.stop != "" || s.base.Err() != nil {
			s.mu.Unlock()
			return false
		}
		var waiting []string
		for _, dependency := range e.plane.DependsOn {
			if s.planes[dependency].state != StateReady {
				waiting = append(waiting, dependency)
			}
		}
		if len(waiting) == 0 {
			s.mu.Unlock()
			return true
		}
		e.reason = "waiting for " + strings.Join(waiting, ", ")
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-life.ctx.Done():
		case <-life.drain:
		}
	}
}

func (s *Supervisor) stoppedLocked(e *entry, life *lifetime, err error) {
	reason := life.stop
	if reason == "" {
		reason = ReasonSupervisorStopped
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		e.lastError = err.Error()
	}
	if e.state != StateDisabled {
		s.transitionLocked(e, StateDisabled, reason)
	}
}

func (s *Supervisor) transitionLocked(e *entry, to State, reason string) {
	from := e.state
	if !CanTransition(from, to) {

		s.config.Logf("%v", &TransitionError{Plane: e.plane.Name, From: from, To: to})
		return
	}
	now := s.config.Clock.Now()
	e.state, e.reason, e.since = to, reason, now
	s.pending = append(s.pending, Change{Plane: e.plane.Name, From: from, To: to, Reason: reason, At: now,
		Capabilities: s.readyCapabilitiesLocked()})
	close(s.changed)
	s.changed = make(chan struct{})
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Supervisor) emit() {
	defer close(s.emitterDone)
	for {
		s.mu.Lock()
		batch, final := s.pending, s.final
		s.pending = nil
		s.mu.Unlock()
		for _, change := range batch {
			s.report(change)
		}
		if len(batch) == 0 {
			if final {
				return
			}
			<-s.notify
		}
	}
}

func (s *Supervisor) report(change Change) {
	if s.config.OnChange == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.config.Logf("plane %s: state change callback panicked: %v", change.Plane, recovered)
		}
	}()
	s.config.OnChange(change)
}

func (s *Supervisor) close() {
	<-s.base.Done()
	s.mu.Lock()
	s.closing = true
	var lives []*lifetime
	for _, name := range s.order {
		if life := s.planes[name].life; life != nil {
			lives = append(lives, life)
		}
	}
	s.mu.Unlock()
	for _, life := range lives {
		<-life.done
	}
	s.mu.Lock()
	s.final = true
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Supervisor) entryLocked(name string) (*entry, error) {
	e := s.planes[name]
	if e == nil {
		return nil, fmt.Errorf("no plane is named %s", name)
	}
	return e, nil
}

func (s *Supervisor) enableEntryLocked(name string) (*entry, error) {
	switch {
	case !s.started:
		return nil, ErrNotStarted
	case s.closing || s.base.Err() != nil:
		return nil, ErrStopped
	}
	return s.entryLocked(name)
}

func (s *Supervisor) runtimeConflictsLocked(descriptor Descriptor) []Failure {
	descriptor.Requirements = nil
	failures := checkPlane(descriptor, func(dependency string) (bool, bool) {
		other := s.planes[dependency]
		return other != nil, other != nil && other.state.Running() && other.state != StateDraining
	})
	known := map[string]Descriptor{}
	var running []string
	for _, name := range s.order {
		if other := s.planes[name]; name != descriptor.Name && other.state.Running() {
			known[name] = other.plane.Descriptor
			running = append(running, name)
		}
	}
	known[descriptor.Name] = descriptor
	for _, failure := range checkShared(known, append(running, descriptor.Name)) {
		if failure.Plane == descriptor.Name {
			failures = append(failures, failure)
		}
	}
	return failures
}

func (s *Supervisor) activeLocked() []string {
	var active []string
	for _, name := range s.order {
		if state := s.planes[name].state; state.Running() && state != StateDraining {
			active = append(active, name)
		}
	}
	return active
}

func (s *Supervisor) stoppingLocked() bool {
	return s.started && (s.closing || s.base.Err() != nil)
}

func (s *Supervisor) dependentsLocked(name string) error {
	var dependents []string
	for _, other := range s.order {
		e := s.planes[other]
		if e.state.Running() && e.state != StateDraining && slices.Contains(e.plane.DependsOn, name) {
			dependents = append(dependents, other)
		}
	}
	if len(dependents) == 0 {
		return nil
	}
	return fmt.Errorf("plane %s is needed by %s: stop them first", name, strings.Join(dependents, ", "))
}

func (s *Supervisor) dependencyOrder(names []string) []string {
	var ordered []string
	placed := map[string]bool{}
	var place func(name string)
	place = func(name string) {
		if placed[name] {
			return
		}
		placed[name] = true
		for _, dependency := range s.planes[name].plane.DependsOn {
			place(dependency)
		}
		ordered = append(ordered, name)
	}
	for _, name := range names {
		place(name)
	}
	return ordered
}

func (s *Supervisor) recentCrashesLocked(e *entry) []time.Time {
	cutoff := s.config.Clock.Now().Add(-s.config.QuarantineWindow)
	e.crashes = slices.DeleteFunc(e.crashes, func(at time.Time) bool { return !at.After(cutoff) })
	return e.crashes
}

func (s *Supervisor) statusLocked(e *entry) Status {
	return Status{Name: e.plane.Name, State: e.state, Reason: e.reason, Since: e.since,
		Capabilities: slices.Clone(e.plane.Capabilities), Restarts: e.restarts,
		RecentCrashes: len(s.recentCrashesLocked(e)), LastError: e.lastError}
}

func (s *Supervisor) readyCapabilitiesLocked() []string {
	var capabilities []string
	for _, name := range s.order {
		if e := s.planes[name]; e.state == StateReady {
			capabilities = append(capabilities, e.plane.Capabilities...)
		}
	}
	slices.Sort(capabilities)
	return slices.Compact(capabilities)
}

func wait(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func cloneDescriptor(d Descriptor) Descriptor {
	d.Capabilities = slices.Clone(d.Capabilities)
	d.Requirements = slices.Clone(d.Requirements)
	d.Listeners = slices.Clone(d.Listeners)
	d.DependsOn = slices.Clone(d.DependsOn)
	return d
}

func startingFailures(err error, names, active []string) error {
	var validation *ValidationError
	if err == nil || !errors.As(err, &validation) {
		return err
	}
	var mine []Failure
	for _, failure := range validation.Failures {
		if slices.Contains(names, failure.Plane) && !slices.Contains(active, failure.Plane) {
			mine = append(mine, failure)
		}
	}
	if len(mine) == 0 {
		return nil
	}
	return &ValidationError{Failures: mine}
}
