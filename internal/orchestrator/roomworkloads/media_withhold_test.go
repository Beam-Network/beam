package roomworkloads

import (
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestWithheldMediaReportsNoRoleAndPlacesNothingWhileItRuns(t *testing.T) {
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: time.Now}, workers,
		&cancelRecordingControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	manager := &Manager{dispatcher: dispatcher, mediaNodes: newMediaNodes(dispatcher, time.Now)}
	region := "weur"
	if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1", NodeID: "node-1",
		Status: "active"}, now); err != nil {
		t.Fatal(err)
	}
	if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1", Status: "active",
		Capabilities: []string{"room.media"}, ObservedAt: now,
		Media: &mediacontracts.WorkerCapacity{WorkerID: "worker-1", Roles: []string{"media.sfu"}, RegionClaim: &region}}, now); err != nil {
		t.Fatal(err)
	}
	roles := func() []string {
		report, _ := manager.MediaCapacityReport("hotkey-1", now)
		if len(report.Workers) != 1 {
			t.Fatalf("report workers %+v", report.Workers)
		}
		return report.Workers[0].Roles
	}
	if got := roles(); len(got) != 1 {
		t.Fatalf("roles before the withdrawal: %v", got)
	}
	manager.WithholdMedia(true)
	if got := roles(); len(got) != 0 {
		t.Fatalf("a withheld media part reports roles %v", got)
	}
	if !manager.MediaRunning() || !manager.MediaWithheld() || len(manager.MediaCapabilities()) != 0 {
		t.Fatal("withholding stopped media, or it still advertises node roles")
	}
	if _, err := manager.mediaNodes.place(contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{}, nil, domain.Resources{},
		nil); !errors.Is(err, ErrMediaWithheld) {
		t.Fatalf("placement while withheld: %v", err)
	}
	manager.WithholdMedia(false)
	if got := roles(); len(got) != 1 {
		t.Fatalf("roles after the restoration: %v", got)
	}
}
