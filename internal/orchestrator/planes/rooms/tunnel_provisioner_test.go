package rooms

import (
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
)

func tunnelProvisionerFixture(t *testing.T) (*TunnelConnector, *roomtransfer.Service, *roomworkloads.Manager) {
	t.Helper()
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator", Now: func() time.Time { return now }},
		workers, fakeWCPControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	rooms, err := roomtransfer.NewService(roomtransfer.Config{Now: func() time.Time { return now }}, tasks, roomtransfer.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := roomworkloads.OpenManager(t.TempDir(), tasks)
	if err != nil {
		t.Fatal(err)
	}
	connector, err := NewTunnelConnector(session.NATSConfig{ResultSubject: "tunnel.results", ProvisionSubject: "tunnel.provision"}, tasks, rooms)
	if err != nil {
		t.Fatal(err)
	}
	connector.AttachRoomWorkloads(manager)
	return connector, rooms, manager
}

func registered(rooms *roomtransfer.Service, manager *roomworkloads.Manager, value interface {
	roomtransfer.Provisioner
	roomworkloads.Provisioner
}) (bool, bool) {
	if value == nil {
		return rooms.ReplaceProvisioner(nil, nil), manager.ReplaceProvisioner(nil, nil)
	}
	return rooms.ReplaceProvisioner(value, value), manager.ReplaceProvisioner(value, value)
}

func TestTunnelConnectorKeepsConfiguredRoomProvisioner(t *testing.T) {
	connector, rooms, manager := tunnelProvisionerFixture(t)
	coordinator, err := NewRoomTunnelHTTPProvisioner("https://coordinator.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	rooms.RegisterProvisioner(coordinator)
	manager.RegisterProvisioner(coordinator)

	release := connector.claimProvisioners()
	if roomsOK, workloadsOK := registered(rooms, manager, coordinator); !roomsOK || !workloadsOK {
		t.Fatalf("the Tunnel NATS connector replaced the coordinator: rooms=%t workloads=%t", roomsOK, workloadsOK)
	}
	release()
	if roomsOK, workloadsOK := registered(rooms, manager, coordinator); !roomsOK || !workloadsOK {
		t.Fatalf("the Tunnel NATS connector removed the coordinator on exit: rooms=%t workloads=%t", roomsOK, workloadsOK)
	}
}

func TestTunnelConnectorProvisionsWithoutCoordinator(t *testing.T) {
	connector, rooms, manager := tunnelProvisionerFixture(t)
	release := connector.claimProvisioners()
	if roomsOK, workloadsOK := registered(rooms, manager, connector); !roomsOK || !workloadsOK {
		t.Fatalf("the Tunnel NATS connector is not the provisioner: rooms=%t workloads=%t", roomsOK, workloadsOK)
	}
	release()
	if roomsOK, workloadsOK := registered(rooms, manager, nil); !roomsOK || !workloadsOK {
		t.Fatalf("the Tunnel NATS connector stayed the provisioner after it stopped: rooms=%t workloads=%t", roomsOK, workloadsOK)
	}
}

func TestTunnelConnectorReleasesOnlyItsOwnProvisioner(t *testing.T) {
	connector, rooms, manager := tunnelProvisionerFixture(t)
	release := connector.claimProvisioners()
	coordinator, err := NewRoomTunnelHTTPProvisioner("https://coordinator.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	rooms.RegisterProvisioner(coordinator)
	manager.RegisterProvisioner(coordinator)
	release()
	if roomsOK, workloadsOK := registered(rooms, manager, coordinator); !roomsOK || !workloadsOK {
		t.Fatalf("the Tunnel NATS connector removed a provisioner it did not install: rooms=%t workloads=%t", roomsOK, workloadsOK)
	}
}
