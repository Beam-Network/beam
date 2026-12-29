package planes

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []fakeWaiter
	calls   chan time.Duration
}

type fakeWaiter struct {
	at time.Time
	ch chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), calls: make(chan time.Duration, 256)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
	} else {
		c.waiters = append(c.waiters, fakeWaiter{at: c.now.Add(d), ch: ch})
	}
	c.mu.Unlock()
	c.calls <- d
	return ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waiters[:0]
	for _, waiter := range c.waiters {
		if !waiter.at.After(c.now) {
			waiter.ch <- c.now
			continue
		}
		kept = append(kept, waiter)
	}
	c.waiters = kept
}

func (c *fakeClock) nextAfter(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-c.calls:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("no timer was started")
		return 0
	}
}

type changeLog struct {
	mu      sync.Mutex
	changes []Change
}

func (l *changeLog) add(change Change) {
	l.mu.Lock()
	l.changes = append(l.changes, change)
	l.mu.Unlock()
}

func (l *changeLog) all() []Change {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Change(nil), l.changes...)
}

func waitState(t *testing.T, s *Supervisor, name string, want State) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, ok := s.Status(name)
		if !ok {
			t.Fatalf("no plane %s", name)
		}
		if status.State == want {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plane %s is %s (%s), want %s", name, status.State, status.Reason, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func startSupervisor(t *testing.T, config Config, planes ...Plane) *Supervisor {
	t.Helper()
	s, err := NewSupervisor(config, planes...)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s
}

func servePlane(name string, capabilities ...string) Plane {
	return Plane{Descriptor: Descriptor{Name: name, Capabilities: capabilities},
		Run: func(ctx context.Context, handle *Handle) error {
			handle.Ready()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-handle.Draining():
				return nil
			}
		}}
}

func quiet(string, ...any) {}
