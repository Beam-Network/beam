package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/nats-io/nats.go"
)

func shortenControlRetryTimings(t *testing.T) {
	t.Helper()
	interval, initial, maximum := controlHeartbeatInterval, controlRetryInitialBackoff, controlRetryMaxBackoff
	controlHeartbeatInterval, controlRetryInitialBackoff, controlRetryMaxBackoff = time.Millisecond, time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() {
		controlHeartbeatInterval, controlRetryInitialBackoff, controlRetryMaxBackoff = interval, initial, maximum
	})
}

func newRetryTestControl(t *testing.T, connection *sessiontest.FakeConn) *Control {
	t.Helper()
	return NewControl(NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "http://gateway.test",
		RequestTimeout: time.Second}, connection, newTransferPlane(false))
}

func TestTransientControlErrorClassification(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name      string
		ctx       context.Context
		err       error
		transient bool
	}{
		{name: "timeout", ctx: context.Background(), err: nats.ErrTimeout, transient: true},
		{name: "no responders", ctx: context.Background(), err: nats.ErrNoResponders, transient: true},
		{name: "request deadline", ctx: context.Background(), err: context.DeadlineExceeded, transient: true},
		{name: "parent ended", ctx: ended, err: context.DeadlineExceeded},
		{name: "connection closed", ctx: context.Background(), err: nats.ErrConnectionClosed},
		{name: "core rejection", ctx: context.Background(), err: errors.New("BeamCore rejected heartbeat with error: orchestrator_not_registered")},
	} {
		if got := transientControlError(test.ctx, test.err); got != test.transient {
			t.Fatalf("%s: transient=%t want %t", test.name, got, test.transient)
		}
	}
}

func TestRoomControlHeartbeatToleratesTransientFailuresBelowLimit(t *testing.T) {
	shortenControlRetryTimings(t)
	heartbeatErrors := []error{nats.ErrTimeout, nats.ErrNoResponders, nil, nil,
		nats.ErrTimeout, context.DeadlineExceeded, nats.ErrTimeout, nats.ErrNoResponders}
	capabilityErrors := []error{context.DeadlineExceeded, nil}
	heartbeats, capabilityUpdates := 0, 0
	scripted := func(errs []error, index int) error {
		if index < len(errs) {
			return errs[index]
		}
		return nil
	}
	connection := &sessiontest.FakeConn{RequestErr: func(messageType string) error {
		switch messageType {
		case "heartbeat":
			heartbeats++
			return scripted(heartbeatErrors, heartbeats-1)
		case "capability_update":
			capabilityUpdates++
			return scripted(capabilityErrors, capabilityUpdates-1)
		}
		return nil
	}}
	control := newRetryTestControl(t, connection)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	failures := make(chan error, 1)
	control.runHeartbeat(ctx, failures)
	select {
	case err := <-failures:
		if !errors.Is(err, nats.ErrNoResponders) {
			t.Fatalf("heartbeat failure=%v", err)
		}
	default:
		t.Fatal("heartbeat stopped without reporting a failure")
	}
	if heartbeats != len(heartbeatErrors) || capabilityUpdates != len(capabilityErrors) {
		t.Fatalf("heartbeat must fail on the fourth consecutive transient failure: heartbeats=%d capability_updates=%d",
			heartbeats, capabilityUpdates)
	}
}

func TestRoomControlHeartbeatFailsImmediatelyOnNonTransientError(t *testing.T) {
	shortenControlRetryTimings(t)
	for _, test := range []struct {
		name       string
		connection *sessiontest.FakeConn
		check      func(error) bool
	}{
		{
			name: "core rejection",
			connection: &sessiontest.FakeConn{Reply: func(string) map[string]any {
				return map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
			}},
			check: func(err error) bool {
				return err != nil && strings.Contains(err.Error(), "BeamCore rejected heartbeat")
			},
		},
		{
			name:       "connection closed",
			connection: &sessiontest.FakeConn{RequestErr: func(string) error { return nats.ErrConnectionClosed }},
			check:      func(err error) bool { return errors.Is(err, nats.ErrConnectionClosed) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			control := newRetryTestControl(t, test.connection)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			failures := make(chan error, 1)
			control.runHeartbeat(ctx, failures)
			select {
			case err := <-failures:
				if !test.check(err) {
					t.Fatalf("heartbeat failure=%v", err)
				}
			default:
				t.Fatal("heartbeat stopped without reporting a failure")
			}
			if heartbeats := test.connection.Count("heartbeat"); heartbeats != 1 {
				t.Fatalf("non-transient heartbeat failure was retried: heartbeats=%d", heartbeats)
			}
		})
	}
}

func TestRoomControlBindRetriesTransientStartupFailures(t *testing.T) {
	shortenControlRetryTimings(t)
	registerErrors := []error{nats.ErrNoResponders, nats.ErrTimeout, context.DeadlineExceeded}
	registers, capabilityUpdates := 0, 0
	connection := &sessiontest.FakeConn{RequestErr: func(messageType string) error {
		switch messageType {
		case "register":
			registers++
			if registers <= len(registerErrors) {
				return registerErrors[registers-1]
			}
		case "capability_update":
			capabilityUpdates++
			if capabilityUpdates == 1 {
				return nats.ErrTimeout
			}
		}
		return nil
	}}
	control := newRetryTestControl(t, connection)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := control.bind(ctx)
	if err != nil {
		t.Fatalf("bind error=%v", err)
	}
	defer session.close()
	if registers != len(registerErrors)+1 || capabilityUpdates != 2 {
		t.Fatalf("bind must retry transient startup failures: registers=%d capability_updates=%d", registers, capabilityUpdates)
	}
	if len(connection.Subscriptions()) != 2 {
		t.Fatalf("bind did not subscribe after startup succeeded: %d subscriptions", len(connection.Subscriptions()))
	}
}

func TestRoomControlBindFailsWithoutRetryOnCoreRejection(t *testing.T) {
	shortenControlRetryTimings(t)
	connection := &sessiontest.FakeConn{Reply: func(string) map[string]any {
		return map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
	}}
	control := newRetryTestControl(t, connection)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := control.bind(ctx); err == nil || !strings.Contains(err.Error(), "register Orchestrator: BeamCore rejected register") {
		t.Fatalf("bind error=%v", err)
	}
	if registers := connection.Count("register"); registers != 1 || len(connection.Requests()) != 1 {
		t.Fatalf("Core rejection was retried: registers=%d requests=%d", registers, len(connection.Requests()))
	}
	if len(connection.Subscriptions()) != 0 {
		t.Fatalf("rejected bind subscribed: %d subscriptions", len(connection.Subscriptions()))
	}
}
