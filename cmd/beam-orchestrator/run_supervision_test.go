package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/runs"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
	"github.com/Beam-Network/beam/internal/planes"
)

type noCircuits struct{ noWorkers }

func (noCircuits) UpsertCrossCircuit(context.Context, circuit.Plan, []string) error {
	return errNoWorker
}

func TestRunsPlaneUnderTheSupervisor(t *testing.T) {
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, noWorkers{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	roomWorkloads, err := roomworkloads.OpenManager(t.TempDir(), tasks)
	if err != nil {
		t.Fatal(err)
	}
	config := session.NATSConfig{URL: "nats://127.0.0.1:1", Hotkey: "hotkey-1", GatewayURL: "https://orchestrator.test"}
	policy := runs.ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}}
	action, err := runs.NewActionConnector(config, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	run, err := runs.NewRunConnector(config, policy, tasks, workers, noCircuits{}, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.OpenState(filepath.Join(t.TempDir(), "run-plane.json")); err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)
	configured, err := controlPlanes(tasks, nil, roomWorkloads, nil, run)
	if err != nil {
		t.Fatal(err)
	}
	built, err := newConnectors(tasks, nil, roomWorkloads, configured.list(), config, session.NATSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	supervised, err := supervisePlanes(ctx, built, configured, tasks, roomWorkloads, action)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		supervised.Stop()
	})
	awaitPlane(t, supervised, "runs", func(status supervision.Status) bool { return status.State == planes.StateReady })
	if !action.RunsAvailable() {
		t.Fatal("a ready runs plane takes no runs")
	}

	if !supervised.Fail("runs", runs.PlanePanic{Where: "seat_start", Value: "broken", Rebuild: true}) {
		t.Fatal("the running runs plane did not take the failure")
	}
	status := awaitPlane(t, supervised, "runs", func(status supervision.Status) bool {
		return status.State == planes.StateReady && status.Restarts == 1
	})
	if !action.RunsAvailable() || run.NeedsRebuild() || run.Suspended() {
		t.Fatalf("restarted runs plane: %+v, available %t", status, action.RunsAvailable())
	}

	if _, err := supervised.Act(ctx, "runs", supervision.ActionDisable); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if action.RunsAvailable() || run.Suspended() {
		t.Fatalf("disabled runs plane: available %t, suspended %t", action.RunsAvailable(), run.Suspended())
	}
	if _, err := supervised.Act(ctx, "runs", supervision.ActionEnable); err != nil {
		t.Fatal(err)
	}
	awaitPlane(t, supervised, "runs", func(status supervision.Status) bool { return status.State == planes.StateReady })
	if !action.RunsAvailable() {
		t.Fatal("an enabled runs plane takes no runs")
	}
}
