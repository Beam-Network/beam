package rooms

import (
	"context"
	"errors"
	"testing"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func TestRoomResultReplayFinishesOnlyConfirmedOrPermanentlyMissingTransfers(t *testing.T) {
	for _, test := range []struct {
		received  bool
		reason    string
		wantError bool
	}{
		{true, "", false}, {false, "transfer_not_found", false},
		{false, "verification_pending", true}, {false, "", true},
		{false, "stale_attempt", true}, {false, "invalid_room_task_result_payload", true},
	} {
		connection := &sessiontest.FakeConn{Reply: func(string) map[string]any {
			return map[string]any{"type": "room_task_result_ack", "received": test.received, "reason": test.reason}
		}}
		control := session.NewControl(NATSConfig{Environment: "dev", Hotkey: "hotkey-1"}, connection)
		err := submitRoomTaskResult(context.Background(), control, contracts.RoomTaskResult{})
		if (err != nil) != test.wantError {
			t.Fatalf("received=%v reason=%q error=%v", test.received, test.reason, err)
		}
		var terminal *dispatch.TerminalDeliveryError
		wantTerminal := test.reason == "stale_attempt" || test.reason == "invalid_room_task_result_payload"
		if errors.As(err, &terminal) != wantTerminal {
			t.Fatalf("reason=%q terminal disposition=%v, want %v", test.reason, errors.As(err, &terminal), wantTerminal)
		}
	}
}
