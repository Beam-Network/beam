package runs

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type recordingExchange struct {
	mu       sync.Mutex
	calls    chan string
	reporter RoomWorkloadReporter
}

func (e *recordingExchange) HandleExchangeOffer(context.Context, []byte) { e.calls <- "exchange offer" }
func (e *recordingExchange) HandleExchangeCancel(context.Context, []byte) {
	e.calls <- "exchange cancel"
}
func (e *recordingExchange) HandleWorkspaceOffer(context.Context, []byte) {
	e.calls <- "workspace offer"
}
func (e *recordingExchange) HandleWorkspaceCancel(context.Context, []byte) {
	e.calls <- "workspace cancel"
}
func (e *recordingExchange) SetRoomWorkloadReporter(reporter RoomWorkloadReporter) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reporter = reporter
}

func TestRunPlaneHandsExchangeAndWorkspaceMessagesToTheRunConnector(t *testing.T) {
	exchange := &recordingExchange{calls: make(chan string, 1)}
	plane := NewPlane(exchange)
	for _, test := range []struct {
		messageType string
		kind        domain.Kind
		want        string
	}{
		{contracts.RoomWorkloadOffer, ExchangeSessionKind, "exchange offer"},
		{contracts.RoomWorkloadCancel, ExchangeSessionKind, "exchange cancel"},
		{contracts.RoomWorkloadOffer, WorkspaceLegKind, "workspace offer"},
		{contracts.RoomWorkloadCancel, WorkspaceLegKind, "workspace cancel"},
	} {
		encoded := sessiontest.Payload(t, map[string]any{"type": test.messageType, "kind": string(test.kind), "workload_id": "w-1"})
		if err := plane.Handle(context.Background(), test.messageType, encoded); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-exchange.calls:
			if got != test.want {
				t.Fatalf("%s %s: %s, want %s", test.messageType, test.kind, got, test.want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s %s did not reach the run connector", test.messageType, test.kind)
		}
	}
	other := sessiontest.Payload(t, map[string]any{"type": contracts.RoomWorkloadOffer, "kind": "room.stream", "workload_id": "w-1"})
	if err := plane.Handle(context.Background(), contracts.RoomWorkloadOffer, other); err == nil {
		t.Fatal("a room.stream offer was taken as a run exchange")
	}
	mistyped := sessiontest.Payload(t, map[string]any{"type": contracts.RoomWorkloadCancel, "kind": string(ExchangeSessionKind)})
	if err := plane.Handle(context.Background(), contracts.RoomWorkloadOffer, mistyped); err == nil {
		t.Fatal("a payload whose type differs from its subject was accepted")
	}
}

func TestRunPlaneReportsOnTheControlSessionOnly(t *testing.T) {
	exchange := &recordingExchange{}
	plane := NewPlane(exchange)
	reporter := func() RoomWorkloadReporter {
		exchange.mu.Lock()
		defer exchange.mu.Unlock()
		return exchange.reporter
	}

	stop := plane.Open(context.Background(), session.NewControl(session.NATSConfig{}, nil))
	if reporter() != nil {
		t.Fatal("a reporter without a control session")
	}
	stop()
	connection := &sessiontest.FakeConn{}
	stop = plane.Open(context.Background(), session.NewControl(session.NATSConfig{Environment: "dev", Hotkey: "hotkey-1",
		GatewayURL: "http://gateway.test"}, connection))
	if err := reporter().ReportRoomWorkload(context.Background(), "room_workload_progress", map[string]any{"workload_id": "w-1"}); err != nil {
		t.Fatal(err)
	}
	if requests := connection.Requests(); len(requests) != 1 ||
		requests[0].Subject != "beam.orch.control.v2.dev.orch.hotkey-1.room_workload_progress" {
		t.Fatalf("reports %+v", requests)
	}
	stop()
	if reporter() != nil {
		t.Fatal("the reporter outlived its session")
	}
}
