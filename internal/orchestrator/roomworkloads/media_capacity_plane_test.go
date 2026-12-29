package roomworkloads

import (
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestWorkerWithoutMediaCapacityIsLeftOutOfTheCapacityReport(t *testing.T) {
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
	observe := func(workerID string, media *mediacontracts.WorkerCapacity) {
		t.Helper()
		if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: workerID,
			NodeID: "node-" + workerID, Status: "active"}, now); err != nil {
			t.Fatal(err)
		}
		if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: workerID, NodeID: "node-" + workerID,
			Status: "active", Capabilities: []string{"room.media"}, ObservedAt: now, Media: media}, now); err != nil {
			t.Fatal(err)
		}
	}
	capacity := func(workerID string) *mediacontracts.WorkerCapacity {
		return &mediacontracts.WorkerCapacity{WorkerID: workerID, Roles: []string{"media.sfu"}, RegionClaim: &region}
	}
	observe("worker-ready", capacity("worker-ready"))
	observe("worker-restarting", nil)

	report, fingerprint := manager.MediaCapacityReport("hotkey-1", now)
	if len(report.Workers) != 1 || report.Workers[0].WorkerID != "worker-ready" {
		t.Fatalf("report workers = %+v, want only worker-ready", report.Workers)
	}
	for _, worker := range report.Workers {
		if worker.WorkerID == "worker-restarting" {
			t.Fatalf("a Worker without media capacity is reported (roles %v): Core would drain its nodes", worker.Roles)
		}
	}

	observe("worker-restarting", capacity("worker-restarting"))
	report, again := manager.MediaCapacityReport("hotkey-1", now)
	if len(report.Workers) != 2 {
		t.Fatalf("report workers = %+v, want both", report.Workers)
	}
	for _, worker := range report.Workers {
		if len(worker.Roles) != 1 || worker.Roles[0] != "media.sfu" {
			t.Fatalf("%s reported with roles %v", worker.WorkerID, worker.Roles)
		}
	}
	if again == fingerprint {
		t.Fatal("the fingerprint did not change when the Worker came back")
	}
}
