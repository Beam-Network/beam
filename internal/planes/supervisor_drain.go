package planes

import (
	"context"
	"time"
)

func (s *Supervisor) Drain(ctx context.Context, name string) error {
	return s.DrainWithin(ctx, name, 0)
}

func (s *Supervisor) DrainWithin(ctx context.Context, name string, timeout time.Duration) error {
	explicit := timeout > 0
	if !explicit {
		timeout = s.config.DrainTimeout
	}
	s.mu.Lock()
	e, err := s.entryLocked(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if s.stoppingLocked() {
		s.mu.Unlock()
		return ErrStopped
	}
	life := e.life
	switch e.state {
	case StateDisabled:
		s.mu.Unlock()
		return nil
	case StateQuarantined:
		s.transitionLocked(e, StateDisabled, ReasonDrained)
		s.mu.Unlock()
		return nil
	case StateDraining:
		if explicit {
			s.armDrainLocked(e, life, timeout)
		}
		s.mu.Unlock()
		return wait(ctx, life.done)
	}
	if err := s.dependentsLocked(name); err != nil {
		s.mu.Unlock()
		return err
	}
	life.stop = ReasonDrained
	if e.state == StateCrashed && !s.config.RestartToDrain {

		life.cancel()
		s.mu.Unlock()
		return wait(ctx, life.done)
	}
	s.transitionLocked(e, StateDraining, "drain requested")
	close(life.drain)
	s.armDrainLocked(e, life, timeout)
	s.mu.Unlock()
	return wait(ctx, life.done)
}

func (s *Supervisor) armDrainLocked(e *entry, life *lifetime, timeout time.Duration) {
	life.drainArm++
	arm := life.drainArm
	go func() {
		select {
		case <-s.config.Clock.After(timeout):
			s.mu.Lock()
			current := life.drainArm == arm
			s.mu.Unlock()
			if current {
				s.config.Logf("plane %s: still draining after %s, stopping it", e.plane.Name, timeout)
				life.cancel()
			}
		case <-life.done:
		}
	}()
}
