package media

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestMediaMessagesRefusedForAnUnknownControlSessionAreRetried(t *testing.T) {
	for _, messageType := range []string{mediacontracts.UsageReportType, mediacontracts.SessionEventType, mediacontracts.CertRequestType,
		mediacontracts.CapacityReportType, mediacontracts.NodeOfferRequestType} {
		control := newTestControl(&sessiontest.FakeConn{Reply: func(string) map[string]any {
			return map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
		}})
		_, err := requestReply(context.Background(), control, messageType, json.RawMessage(`{"sequence":8}`))
		var refusal *roomworkloads.MediaRefusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s: error %v is not a media refusal", messageType, err)
		}
		if !refusal.RetryLater() {
			t.Fatalf("%s: orchestrator_not_registered must leave the message to send again: %+v", messageType, refusal)
		}
	}
}

func TestMediaMessagesRefusedForGoodAreStillDropped(t *testing.T) {
	for _, reason := range []string{"invalid_payload", "unknown_workload", "invalid_subject"} {
		control := newTestControl(&sessiontest.FakeConn{Reply: func(string) map[string]any {
			return map[string]any{"type": "error", "reason": reason}
		}})
		_, err := requestReply(context.Background(), control, mediacontracts.UsageReportType, json.RawMessage(`{"sequence":8}`))
		var refusal *roomworkloads.MediaRefusal
		if !errors.As(err, &refusal) || refusal.RetryLater() {
			t.Fatalf("%s: want a final refusal, got %v", reason, err)
		}
	}
}

func TestNonMediaRequestsKeepOrchestratorNotRegisteredFinal(t *testing.T) {
	control := newTestControl(&sessiontest.FakeConn{Reply: func(string) map[string]any {
		return map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
	}})
	err := control.Request(context.Background(), "heartbeat", map[string]any{})
	var refusal *roomworkloads.MediaRefusal
	if err == nil || errors.As(err, &refusal) || session.TransientControlError(context.Background(), err) {
		t.Fatalf("heartbeat error=%v", err)
	}
}

func newTestControl(connection *sessiontest.FakeConn) *session.Control {
	return session.NewControl(session.NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "http://gateway.test",
		RequestTimeout: time.Second}, connection)
}
