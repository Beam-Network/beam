package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
)

type panickingPlane struct{ *fakePlane }

func (panickingPlane) Handle(context.Context, string, []byte) error { panic("plane broke") }

func TestAPlanePanicIsRecoveredAndReported(t *testing.T) {
	plane := panickingPlane{newTransferPlane(false)}
	control := NewControl(NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "https://orchestrator.test",
		RequestTimeout: time.Second}, &sessiontest.FakeConn{}, plane)
	control.families = newControlFamilies()
	var mu sync.Mutex
	var reported []*PlanePanic
	connector := &BeamCoreConnector{}
	connector.OnPlanePanic(func(panicked *PlanePanic) {
		mu.Lock()
		reported = append(reported, panicked)
		mu.Unlock()
	})
	control.onPanic = connector.reportPanic
	router := control.newRouter(nil)
	err := router.dispatch(context.Background(), "task_offer_batch",
		sessiontest.Payload(t, map[string]any{"type": "task_offer_batch", "batch_id": "batch-1"}))
	var panicked *PlanePanic
	if !errors.As(err, &panicked) || panicked.Plane != Plane(plane) || panicked.MessageType != "task_offer_batch" {
		t.Fatalf("dispatch: %v, want the plane's panic", err)
	}
	if err := control.processRoomWorkloadJob(context.Background(), roomWorkloadJob{workloadID: "wl-1", plane: plane}); !errors.As(err, &panicked) {
		t.Fatalf("queued job: %v, want the plane's panic", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reported) != 2 || reported[0].Plane != Plane(plane) || len(reported[0].Stack) == 0 {
		t.Fatalf("reported %+v, want both panics", reported)
	}

	connector.OnPlanePanic(nil)
	if err := router.dispatch(context.Background(), "task_offer_batch",
		sessiontest.Payload(t, map[string]any{"type": "task_offer_batch", "batch_id": "batch-2"})); !errors.As(err, &panicked) {
		t.Fatalf("dispatch without a handler: %v", err)
	}
}

func TestCapabilityUpdateNotAppliedIsSentAgain(t *testing.T) {
	applied := map[string]any{"type": "capability_update_ack", "accepted": true, "applied": false}
	connection := &sessiontest.FakeConn{Reply: func(messageType string) map[string]any {
		if messageType == "capability_update" {
			return applied
		}
		return map[string]any{"type": sessiontest.ReplyType(messageType)}
	}}
	control := NewControl(NATSConfig{Environment: "dev", Hotkey: "hotkey-1", GatewayURL: "https://orchestrator.test",
		RequestTimeout: time.Second}, connection, newTransferPlane(false))
	ctx := context.Background()
	for range 2 {
		if err := control.publishCapability(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	if sent := connection.Count("capability_update"); sent != 2 {
		t.Fatalf("sent %d capability_update, want each heartbeat to send the unapplied manifest", sent)
	}
	if control.lastCapabilityFingerprint != "" {
		t.Fatal("an unapplied manifest was fingerprinted")
	}
	applied = map[string]any{"type": "capability_update_ack", "accepted": true, "applied": true}
	for range 2 {
		if err := control.publishCapability(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	if sent := connection.Count("capability_update"); sent != 3 {
		t.Fatalf("sent %d capability_update, want the applied manifest sent once", sent)
	}
	control.lastCapabilityFingerprint = ""
	applied = map[string]any{"type": "capability_update_ack", "accepted": true}
	for range 2 {
		if err := control.publishCapability(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	if sent := connection.Count("capability_update"); sent != 4 {
		t.Fatalf("sent %d capability_update, want an ack without applied to count as applied", sent)
	}
}
