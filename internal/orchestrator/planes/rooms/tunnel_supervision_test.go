package rooms

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	tunneladapter "github.com/Beam-Network/beam/internal/workload/adapters/tunnel"
)

func TestTunnelRoomAssignmentsFollowTheRoomsPlane(t *testing.T) {

	connector := &TunnelConnector{}
	assignment, err := json.Marshal(TunnelMessage{EventID: "event-1", Type: "room_assignment",
		RoomAssignment: &tunneladapter.RoomAssignment{AssignmentID: "assignment-1", RoomID: "room-1", Role: "shard",
			ListenAddress: "127.0.0.1:9000", Members: map[string]string{"member-1": "secret"},
			OfferExpiresAt: time.Now().Add(time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	connector.SetRoomsAvailable(false)
	if err := connector.handle(context.Background(), assignment); !errors.Is(err, errRoomsWithdrawn) {
		t.Fatalf("room assignment while the rooms plane is withdrawn: %v", err)
	}
	var reported []error
	connector.OnPanic(func(err error) { reported = append(reported, err) })
	connector.SetRoomsAvailable(true)
	err = connector.handle(context.Background(), assignment)
	if err == nil || !strings.Contains(err.Error(), "panicked") || len(reported) != 1 {
		t.Fatalf("a panic of the handler: %v, reported %v", err, reported)
	}
}
