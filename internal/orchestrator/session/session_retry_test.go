package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/nats-io/nats.go"
)

func shortenSessionRetry(t *testing.T, minimum, maximum time.Duration) {
	t.Helper()
	previousMin, previousMax, previousStable := sessionRetryMinBackoff, sessionRetryMaxBackoff, sessionStableAfter
	sessionRetryMinBackoff, sessionRetryMaxBackoff, sessionStableAfter = minimum, maximum, time.Hour
	t.Cleanup(func() {
		sessionRetryMinBackoff, sessionRetryMaxBackoff, sessionStableAfter = previousMin, previousMax, previousStable
	})
}

func TestRunSessionsReopensWithGrowingBackoffUntilCancelled(t *testing.T) {
	shortenSessionRetry(t, 5*time.Millisecond, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var starts []time.Time
	done := make(chan struct{})
	go func() {
		runSessions(ctx, newSessionHealth("test"), func(context.Context, func()) error {
			starts = append(starts, time.Now())
			if len(starts) == 6 {
				cancel()
			}
			if len(starts)%2 == 0 {
				return nil
			}
			return errors.New("lost")
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runSessions did not return after its context ended")
	}
	if len(starts) != 6 {
		t.Fatalf("sessions opened=%d want 6", len(starts))
	}
	for index, want := range []time.Duration{5, 10, 20, 20, 20} {
		if gap := starts[index+1].Sub(starts[index]); gap < want*time.Millisecond {
			t.Fatalf("session %d reopened after %s, before its backoff of %s", index+2, gap, want*time.Millisecond)
		}
	}
}

type fakeBeamCoreTransport struct {
	conn   *sessiontest.FakeConn
	closed atomic.Bool
}

func (transport *fakeBeamCoreTransport) controlConnection() ControlConn { return transport.conn }

func (transport *fakeBeamCoreTransport) consume(ctx context.Context, _ func(context.Context, []byte) error, _ func()) error {
	<-ctx.Done()
	return nil
}

func (transport *fakeBeamCoreTransport) close() { transport.closed.Store(true) }

func TestBeamCoreConnectorReopensItsSessionAfterEachFailure(t *testing.T) {
	shortenControlRetryTimings(t)
	shortenSessionRetry(t, time.Millisecond, 4*time.Millisecond)
	connector, err := NewBeamCoreConnector(NATSConfig{URL: "nats://127.0.0.1:1", Environment: "dev", Hotkey: "hotkey-1",
		GatewayURL: "http://gateway.test", RequestTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	plane := newTransferPlane(false)
	connector.AttachPlane(plane)
	refused := map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
	scripts := []map[string]map[string]any{
		nil,
		{"register": refused},
		{"capability_update": {"type": "capability_update_ack", "accepted": false, "reason": "invalid_capability"}},
		{"heartbeat": refused},
		{},
	}
	var mu sync.Mutex
	var transports []*fakeBeamCoreTransport
	healthy := make(chan *fakeBeamCoreTransport, 1)
	connector.dial = func(context.Context, NATSConfig) (beamCoreTransport, error) {
		mu.Lock()
		defer mu.Unlock()
		for index, previous := range transports {
			if !previous.closed.Load() {
				t.Errorf("session %d dialled while the connection of session %d is open", len(transports)+1, index+1)
			}
		}
		attempt := len(transports)
		if attempt >= len(scripts) {
			t.Errorf("session %d dialled: the healthy session ended", attempt+1)
			attempt = len(scripts) - 1
		}
		transport := &fakeBeamCoreTransport{conn: &sessiontest.FakeConn{Reply: sessiontest.Replies(scripts[attempt])}}
		transports = append(transports, transport)
		if scripts[attempt] == nil {
			transport.closed.Store(true)
			return nil, nats.ErrNoServers
		}
		if attempt == len(scripts)-1 {
			healthy <- transport
		}
		return transport, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- connector.Run(ctx) }()

	var live *fakeBeamCoreTransport
	select {
	case live = <-healthy:
	case err := <-result:
		t.Fatalf("Run returned during the failures: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the session was not reopened after its failures")
	}

	deadline := time.Now().Add(5 * time.Second)
	heartbeats := func() int {
		count := 0
		for _, request := range live.conn.Requests() {
			if request.Payload["type"] == "heartbeat" {
				count++
			}
		}
		return count
	}
	for heartbeats() < 3 || connector.control.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the reopened session does not heartbeat")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("Run error=%v after its context ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	if !live.closed.Load() || connector.control.Load() != nil {
		t.Fatal("the last session was not closed when Run returned")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(transports) != len(scripts) {
		t.Fatalf("sessions dialled=%d want %d", len(transports), len(scripts))
	}

	plane.mu.Lock()
	defer plane.mu.Unlock()
	if plane.opened != 2 || plane.stopped != 2 {
		t.Fatalf("plane opened %d and stopped %d times, want 2 and 2", plane.opened, plane.stopped)
	}
}
