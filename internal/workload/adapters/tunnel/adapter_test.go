package tunnel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestToRoomWorkloadProducesLeasedMediaService(t *testing.T) {
	spec, err := ToRoomWorkload(RoomAssignment{
		AssignmentID: "assignment-1", RoomID: "room-1", Role: "shard",
		ListenAddress: "127.0.0.1:9000", Members: map[string]string{"member-1": "secret"},
		OfferExpiresAt: time.Now().Add(time.Minute),
	}, domain.Identity{WorkerID: "worker-1"})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Kind != domain.KindRoomMedia || spec.Class != domain.ClassService {
		t.Fatalf("unexpected room workload: %+v", spec)
	}
	var payload contracts.RoomAssignment
	if err := json.Unmarshal(spec.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Protocol != "udp" || payload.Members["member-1"] != "secret" {
		t.Fatalf("unexpected room payload: %+v", payload)
	}
}
