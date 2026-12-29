package rooms

import (
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestNetDirectCapabilityRequiresACapableWorker(t *testing.T) {
	for _, test := range []struct {
		name         string
		capabilities []string
		provisioner  bool
		want         bool
	}{
		{"relay worker", []string{"room.net", contracts.RoomNetDirectCapability}, true, true},
		{"no provisioner", []string{"room.net", contracts.RoomNetDirectCapability}, false, false},
		{"stream only worker", []string{"room.stream", contracts.RoomStreamDirectCapability}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC()
			workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", CreatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: "worker", NodeID: "node",
				Status: "active", JoinedAt: now}, now); err != nil {
				t.Fatal(err)
			}
			capacity := domain.Resources{MemoryBytes: 1 << 30, BandwidthMbps: 100, Connections: 32, Streams: 32}
			if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker", NodeID: "node",
				Status: "active", Capabilities: test.capabilities, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
				t.Fatal(err)
			}
			tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator", Now: func() time.Time { return now }},
				workers, fakeWCPControl{}, dispatch.NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			manager, err := roomworkloads.OpenManager(t.TempDir(), tasks)
			if err != nil {
				t.Fatal(err)
			}
			if test.provisioner {
				manager.RegisterProvisioner(unusedRoomPathProvisioner{})
			}
			manifest := session.NewControl(NATSConfig{Hotkey: "hotkey", SoftwareVersion: "test"}, nil, New(nil, manager)).CapabilityManifest(now)
			for _, capability := range []string{"room.net", contracts.RoomNetDirectCapability} {
				if got := contracts.SupportsCapability(manifest, capability); got != test.want {
					t.Fatalf("%s advertised=%t, want %t (manifest %v)", capability, got, test.want, manifest.Capabilities)
				}
			}
		})
	}
}
