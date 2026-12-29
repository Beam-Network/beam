package session

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buffer := &lockedBuffer{}
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(buffer)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	return buffer
}

func TestSessionHealthAlarmsOnRepeatedFailuresWithoutAnOpenSession(t *testing.T) {
	shortenSessionRetry(t, time.Millisecond, time.Millisecond)
	logs := captureLog(t)
	health := newSessionHealth("test")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempt := 0
	runSessions(ctx, health, func(_ context.Context, opened func()) error {
		attempt++
		switch {
		case attempt <= 6:
			return errors.New("nats: authorization violation")
		case attempt == 7:
			if status := health.snapshot(); status.ConsecutiveFailures != 6 || status.Open {
				t.Errorf("before the open session: %+v", status)
			}
			opened()
			if status := health.snapshot(); !status.Open || status.ConsecutiveFailures != 0 || status.OpenSince == nil {
				t.Errorf("open session: %+v", status)
			}
			return errors.New("connection lost")
		case attempt == 8:
			return errors.New("register refused")
		}
		cancel()
		return nil
	})
	status := health.snapshot()
	if status.Open || status.ConsecutiveFailures != 1 || status.LastError != "register refused" || status.LastErrorAt == nil {
		t.Fatalf("final status %+v", status)
	}
	var alarms []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.HasPrefix(line, "ERROR: ") {
			alarms = append(alarms, line)
		}
	}
	if len(alarms) != 2 || !strings.Contains(alarms[0], "failed 5 times in a row") ||
		!strings.Contains(alarms[1], "failed 6 times in a row") || !strings.Contains(alarms[1], "authorization violation") {
		t.Fatalf("ERROR lines=%q", alarms)
	}
}
