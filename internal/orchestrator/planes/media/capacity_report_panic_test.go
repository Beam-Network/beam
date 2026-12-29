package media

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type idleWorkers struct{}

var errIdle = errors.New("no Worker here")

func (idleWorkers) Offer(context.Context, string, domain.Spec) (workloadruntime.Decision, error) {
	return workloadruntime.Decision{}, errIdle
}
func (idleWorkers) Commit(context.Context, string, domain.Commit) error     { return errIdle }
func (idleWorkers) Cancel(context.Context, string, string, string) error    { return errIdle }
func (idleWorkers) Connected(string) bool                                   { return false }
func (idleWorkers) UpsertCircuit(context.Context, circuit.Plan) error       { return errIdle }
func (idleWorkers) RevokeCircuit(context.Context, circuit.Revocation) error { return errIdle }

func newTestManager(t *testing.T) *roomworkloads.Manager {
	t.Helper()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, idleWorkers{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := roomworkloads.OpenManager(t.TempDir(), tasks)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestCapacityReportLoopRecoversItsPanicsAndStartsAgain(t *testing.T) {
	restoreInterval, restoreMin, restoreMax := mediaRoleCheckInterval, capacityRestartMin, capacityRestartMax
	mediaRoleCheckInterval, capacityRestartMin, capacityRestartMax = time.Millisecond, time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		mediaRoleCheckInterval, capacityRestartMin, capacityRestartMax = restoreInterval, restoreMin, restoreMax
	})
	manager := newTestManager(t)
	plane, err := New(manager)
	if err != nil {
		t.Fatal(err)
	}
	var told atomic.Int32
	manager.OnMediaPanic(func(panicked *roomworkloads.MediaPanic) {
		if panicked.Edge != "capacity reports" {
			t.Errorf("panic edge %q", panicked.Edge)
		}
		told.Add(1)

		if err := manager.StartMedia(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)

		plane.keepCapacityReports(ctx, nil)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for told.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the report loop was contained %d times, want it started again after each panic", told.Load())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the report loop did not stop with its context")
	}
}
