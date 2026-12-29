package session

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func TestRoomControlPreservesCanonicalHotkeyCase(t *testing.T) {
	control := NewControl(NATSConfig{
		Environment: "dev",
		Hotkey:      "  5C9ygkMYxaAWsyHPmg15guYqC6QgNLALfuuxQZLZfFmVXXax  ",
	}, nil)

	if got, want := control.config.Hotkey, "5C9ygkMYxaAWsyHPmg15guYqC6QgNLALfuuxQZLZfFmVXXax"; got != want {
		t.Fatalf("canonical hotkey changed: got %q want %q", got, want)
	}
	if got, want := control.subject("orch", "register"),
		"beam.orch.control.v2.dev.orch.5c9ygkmyxaawsyhpmg15guyqc6qgnlalfuuxqzlzffmvxxax.register"; got != want {
		t.Fatalf("control subject did not normalize its routing token: got %q want %q", got, want)
	}
}

func TestBeamCoreConnectorRejectsConcurrentRun(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- connection
		}
	}()

	connector, err := NewBeamCoreConnector(
		NATSConfig{URL: "nats://" + listener.Addr().String(), Name: "single-owner-test", Hotkey: "hotkey-1",
			GatewayURL: "http://gateway.test"},
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstResult := make(chan error, 1)
	go func() { firstResult <- connector.Run(ctx) }()

	var connection net.Conn
	select {
	case connection = <-accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("first Run did not start its NATS connection")
	}
	if err := connector.Run(context.Background()); err == nil || err.Error() != "BeamCore control session is already running" {
		t.Fatalf("second Run error=%v", err)
	}

	cancel()
	_ = connection.Close()
	select {
	case err := <-firstResult:
		if err != nil {
			t.Fatalf("first Run error=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first Run did not release after its context ended")
	}
}

func TestBeamCoreConnectorRefusesAConfigurationThatCannotConnect(t *testing.T) {
	for _, test := range []struct {
		name   string
		config NATSConfig
		want   string
	}{
		{name: "no control and no task subject", config: NATSConfig{URL: "nats://127.0.0.1:1"},
			want: errBeamCoreControlNotConfigured.Error()},
		{name: "no URL", config: NATSConfig{Hotkey: "hotkey-1", GatewayURL: "http://gateway.test"}, want: "NATS URL is required"},
		{name: "half user/password", config: NATSConfig{URL: "nats://127.0.0.1:1", Hotkey: "hotkey-1",
			GatewayURL: "http://gateway.test", User: "user"}, want: "NATS user/password must be complete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			connector, err := NewBeamCoreConnector(test.config)
			if err != nil {
				t.Fatal(err)
			}
			connector.dial = func(context.Context, NATSConfig) (beamCoreTransport, error) {
				t.Fatal("a configuration that cannot connect was dialled")
				return nil, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := connector.Run(ctx); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Run error=%v, want %q", err, test.want)
			}
		})
	}
}

func TestRoomControlBindCleansPartialSubscriptionOnFlushFailure(t *testing.T) {
	flushErr := errors.New("flush failed")
	connection := &sessiontest.FakeConn{FlushErr: flushErr}
	control := NewControl(NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "http://gateway.test", RequestTimeout: time.Second},
		connection, newTransferPlane(false))

	if _, err := control.bind(context.Background()); !errors.Is(err, flushErr) {
		t.Fatalf("bind error=%v", err)
	}
	subscriptions := connection.Subscriptions()
	if len(subscriptions) != 2 || !subscriptions[0].Unsubscribed || !subscriptions[1].Unsubscribed {
		t.Fatalf("partial subscriptions were not closed: %+v", subscriptions)
	}
	if !connection.FlushHadDeadline() {
		t.Fatal("control subscription flush did not receive a deadline")
	}
}

func TestRoomControlRequestSendsBarePayloadsAndChecksReplyType(t *testing.T) {
	connection := &sessiontest.FakeConn{}
	control := NewControl(NATSConfig{Environment: "dev", Hotkey: "Hotkey-1"}, connection)
	if err := control.Request(context.Background(), "heartbeat", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	request := connection.Requests()[0]
	if request.Subject != "beam.orch.control.v2.dev.orch.hotkey-1.heartbeat" || len(request.Payload) != 1 || request.Payload["type"] != "heartbeat" {
		t.Fatalf("request must be a bare typed payload on its v2 subject: %+v", request)
	}
	connection.Reply = func(string) map[string]any {
		return map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
	}
	err := control.Request(context.Background(), "heartbeat", map[string]any{})
	var rejected *ReplyError
	if !errors.As(err, &rejected) || rejected.ReplyType != "error" || rejected.Reason != "orchestrator_not_registered" ||
		err.Error() != "BeamCore rejected heartbeat with error: orchestrator_not_registered" {
		t.Fatalf("error reply: %v", err)
	}
	connection.Reply = func(string) map[string]any { return map[string]any{"type": "register_ack", "status": "registered"} }
	if err := control.Request(context.Background(), "heartbeat", map[string]any{}); err == nil {
		t.Fatal("reply of another type was accepted")
	}
	connection.Reply = func(string) map[string]any {
		return map[string]any{"type": "task_offer_result_ack", "offer_id": "offer-1", "status": "retry"}
	}
	reply, err := control.RequestReply(context.Background(), "task_offer_result", map[string]any{"offer_id": "offer-1"})
	if err != nil || !strings.Contains(string(reply), `"status":"retry"`) {
		t.Fatalf("the ack is returned to its plane, which reads it: %s, %v", reply, err)
	}
	if err := control.Publish("storage_probe_relay_close", map[string]any{"type": "storage_probe_relay_close"}); err != nil {
		t.Fatal(err)
	}
	if published := connection.Published(); len(published) != 1 ||
		published[0].Subject != "beam.orch.control.v2.dev.orch.hotkey-1.storage_probe_relay_close" {
		t.Fatalf("publication %+v", published)
	}
}

func TestCapabilityManifestFingerprintIgnoresObservationTime(t *testing.T) {
	first := contracts.NewOrchestratorCapabilityManifest("hotkey-1", "0.2.0",
		[]string{contracts.TransferMultipartCapability}, 1, 1, time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC))
	second := contracts.NewOrchestratorCapabilityManifest("hotkey-1", "0.2.0",
		[]string{contracts.TransferMultipartCapability}, 1, 1, time.Date(2026, 8, 26, 12, 1, 0, 0, time.UTC))
	if capabilityManifestFingerprint(first) != capabilityManifestFingerprint(second) {
		t.Fatal("manifest fingerprint changed only because observed_at changed")
	}
	third := contracts.NewOrchestratorCapabilityManifest("hotkey-1", "0.2.0",
		[]string{contracts.TransferMultipartCapability}, 1, 0, first.ObservedAt)
	if capabilityManifestFingerprint(first) == capabilityManifestFingerprint(third) {
		t.Fatal("manifest fingerprint must change when advertised capacity changes")
	}
}
