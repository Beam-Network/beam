package session

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

var (
	sessionRetryMinBackoff = time.Second
	sessionRetryMaxBackoff = 30 * time.Second
	sessionStableAfter     = time.Minute
)

const sessionFailureAlarm = 5

type SessionStatus struct {
	Name string `json:"name"`

	Open      bool       `json:"open"`
	OpenSince *time.Time `json:"open_since,omitempty"`

	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastError           string     `json:"last_error,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
}

type sessionHealth struct {
	mu     sync.Mutex
	status SessionStatus
}

func newSessionHealth(name string) *sessionHealth {
	return &sessionHealth{status: SessionStatus{Name: name}}
}

func (h *sessionHealth) opened(at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status.Open, h.status.OpenSince, h.status.ConsecutiveFailures = true, &at, 0
}

func (h *sessionHealth) ended(err error, opened bool, at time.Time) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status.Open, h.status.OpenSince = false, nil
	h.status.LastError, h.status.LastErrorAt = err.Error(), &at
	if !opened {
		h.status.ConsecutiveFailures++
	}
	return h.status.ConsecutiveFailures
}

func (h *sessionHealth) snapshot() SessionStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	status := h.status
	return status
}

func runSessions(ctx context.Context, health *sessionHealth, open func(ctx context.Context, opened func()) error) {
	name := health.snapshot().Name
	backoff := sessionRetryMinBackoff
	for {
		started := time.Now()
		var once sync.Once
		wasOpened := false
		err := open(ctx, func() {
			once.Do(func() {
				wasOpened = true
				health.opened(time.Now().UTC())
			})
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= sessionStableAfter {
			backoff = sessionRetryMinBackoff
		}
		if err == nil {
			err = errors.New("it ended without an error")
		}
		once.Do(func() {})
		if failures := health.ended(err, wasOpened, time.Now().UTC()); failures >= sessionFailureAlarm {
			log.Printf("ERROR: %s session failed %d times in a row without opening; last cause: %v; opening it again in %s",
				name, failures, err, backoff)
		} else {
			log.Printf("%s session ended: %v; opening it again in %s", name, err, backoff)
		}
		wait := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
		backoff = min(2*backoff, sessionRetryMaxBackoff)
	}
}
