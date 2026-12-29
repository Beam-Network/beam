package rooms

import (
	"slices"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRoomsPlaneFollowsLaneLeaseUpdatesAndStreamRelay(t *testing.T) {
	for _, test := range []struct {
		name  string
		extra []string
		want  bool
	}{
		{"Worker with both", []string{contracts.RoomTransferLeaseRenewalCapability, contracts.RoomTransferStreamRelayCapability}, true},
		{"Worker without them", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC()
			workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", CreatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: "worker", NodeID: "node", Status: "active", JoinedAt: now}, now); err != nil {
				t.Fatal(err)
			}
			capacity := domain.Resources{MemoryBytes: 1 << 30, BandwidthMbps: 100, Connections: 32, Streams: 32}
			capabilities := append([]string{contracts.RoomTransferCapability, contracts.RoomStorageCapability}, test.extra...)
			if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker", NodeID: "node", Status: "active",
				Capabilities: capabilities, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
				t.Fatal(err)
			}
			transport := hybridCapabilityTransport{}
			tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator", Now: func() time.Time { return now }}, workers, transport, dispatch.NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			rooms, err := roomtransfer.NewService(roomtransfer.Config{Now: func() time.Time { return now }}, tasks, roomtransfer.NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			rooms.RegisterProvisioner(transport)
			rooms.RegisterSink(transport)
			plane := New(rooms, nil)
			if !slices.ContainsFunc(plane.Routes(), func(route session.Route) bool {
				return route.Type == "room_lane_lease_update" && route.Family == session.FamilyRoomTransfers && !route.Offer
			}) {
				t.Fatalf("routes %+v lack room_lane_lease_update", plane.Routes())
			}
			manifest := session.NewControl(NATSConfig{Hotkey: "hotkey", SoftwareVersion: "test"}, nil, plane).CapabilityManifest(now)
			for _, capability := range []string{contracts.RoomTransferLeaseRenewalCapability, contracts.RoomTransferStreamRelayCapability} {
				if got := contracts.SupportsCapability(manifest, capability); got != test.want {
					t.Fatalf("%s advertised=%t, want %t", capability, got, test.want)
				}
			}
		})
	}
}
