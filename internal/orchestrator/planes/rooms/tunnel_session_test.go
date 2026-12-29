package rooms

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session"
)

func shortenSessionRetry(t *testing.T, minimum, maximum time.Duration) {
	t.Helper()
	t.Cleanup(session.SetSessionRetryBackoff(minimum, maximum))
}

func TestTunnelConnectorRetriesUntilCancelled(t *testing.T) {
	shortenSessionRetry(t, time.Millisecond, 4*time.Millisecond)
	connector, _, _ := tunnelProvisionerFixture(t)
	connector.config.URL = "nats://127.0.0.1:1"
	connector.config.TaskSubject, connector.config.Stream, connector.config.Durable = "tunnel.tasks", "TUNNEL", "orchestrator"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- connector.Run(ctx) }()
	select {
	case err := <-result:
		t.Fatalf("Run stopped on a connection failure: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := connector.session(); !errors.Is(err, errTunnelSessionClosed) {
		t.Fatalf("no session open, session error=%v", err)
	}
	if status := connector.Session(); status.Open || status.ConsecutiveFailures == 0 || status.LastError == "" {
		t.Fatalf("Tunnel session status %+v, want failures with their cause", status)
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
}

func TestTunnelConnectorRefusesAConfigurationThatCannotConnect(t *testing.T) {
	connector, _, _ := tunnelProvisionerFixture(t)
	connector.config.URL = "nats://127.0.0.1:1"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := connector.Run(ctx); err == nil {
		t.Fatal("a Tunnel connector without a task subject started")
	}
}
