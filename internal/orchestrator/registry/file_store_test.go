package registry

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
)

func TestAutomaticOrchestratorIDIsGeneratedOnceAndRecovered(t *testing.T) {
	store := FileStateStore{Path: filepath.Join(t.TempDir(), "orchestrator.json")}
	orchestratorID, generated, err := ResolveOrchestratorID("", store)
	if err != nil {
		t.Fatal(err)
	}
	if !generated || !strings.HasPrefix(orchestratorID, "orchestrator_") {
		t.Fatalf("orchestrator_id=%q generated=%v", orchestratorID, generated)
	}
	createdAt := time.Now().UTC().Round(0)
	if _, err := NewWithStore(orchestratordomain.Orchestrator{OrchestratorID: orchestratorID, CreatedAt: createdAt}, store); err != nil {
		t.Fatal(err)
	}
	recovered, generated, err := ResolveOrchestratorID("", store)
	if err != nil {
		t.Fatal(err)
	}
	if generated || recovered != orchestratorID {
		t.Fatalf("recovered=%q generated=%v, want %q", recovered, generated, orchestratorID)
	}
	state, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if state.Orchestrator.OrchestratorID != orchestratorID || !state.Orchestrator.CreatedAt.Equal(createdAt) {
		t.Fatalf("persisted Orchestrator=%+v", state.Orchestrator)
	}
}

func TestExplicitOrchestratorIDRemainsAnOverride(t *testing.T) {
	orchestratorID, generated, err := ResolveOrchestratorID("  restored-orchestrator  ", FileStateStore{Path: filepath.Join(t.TempDir(), "missing.json")})
	if err != nil {
		t.Fatal(err)
	}
	if generated || orchestratorID != "restored-orchestrator" {
		t.Fatalf("orchestrator_id=%q generated=%v", orchestratorID, generated)
	}
}

func TestRegistryPersistsMembershipAndObservation(t *testing.T) {
	orchestrator := orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1"}
	store := FileStateStore{Path: filepath.Join(t.TempDir(), "orchestrator.json")}
	first, err := NewWithStore(orchestrator, store)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := first.Join(orchestratordomain.Membership{OrchestratorID: orchestrator.OrchestratorID, WorkerID: "worker-1", NodeID: "node-1"}, now); err != nil {
		t.Fatal(err)
	}
	if err := first.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1", Status: "active"}, now); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewWithStore(orchestrator, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Membership("worker-1"); !ok {
		t.Fatal("membership was not restored")
	}
	if _, ok := reopened.Observation("worker-1"); !ok {
		t.Fatal("observation was not restored")
	}
}
