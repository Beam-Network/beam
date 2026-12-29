package runtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestEngineRecoversCommittedWorkFromFileStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	spec := domain.Spec{
		WorkloadID: "recover-1", AttemptID: "attempt-1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindActionExecute, Class: domain.ClassJob, RequiredCapabilities: []string{"action.execute"},
		Resources: domain.Resources{MemoryBytes: 1024},
		Lease:     domain.Lease{OfferExpiresAt: now.Add(time.Minute), AssignmentExpiresAt: now.Add(time.Minute)},
		Payload:   json.RawMessage(`{}`),
	}
	if err := store.Create(Record{Spec: spec, State: domain.StateRunning, PlanVersion: 4, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	handlers := NewRegistry()
	if err := handlers.Register(successHandler{}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 2048})
	engine, err := NewEngine("worker-1", []string{"action.execute"}, handlers, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-engine.Results():
		if result.State != domain.StateCompleted {
			t.Fatalf("unexpected recovered result: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("recovered workload did not execute")
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	record, err := reopened.Get(spec.Key())
	if err != nil || record.State != domain.StateCompleted {
		t.Fatalf("record=%+v err=%v", record, err)
	}
}

type successHandler struct{}

func (successHandler) Kind() domain.Kind          { return domain.KindActionExecute }
func (successHandler) Validate(domain.Spec) error { return nil }
func (successHandler) Execute(context.Context, domain.Spec) (domain.Result, error) {
	return domain.Result{}, nil
}

func TestEngineRecoverFailsAssignmentsThatNoLongerFit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workloads.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	spec := func(id string) domain.Spec {
		return domain.Spec{
			WorkloadID: id, AttemptID: "attempt-1", Identity: domain.Identity{WorkerID: "worker-1"},
			Kind: domain.KindActionExecute, Class: domain.ClassJob, RequiredCapabilities: []string{"action.execute"},
			Resources: domain.Resources{MemoryBytes: 4096},
			Lease:     domain.Lease{OfferExpiresAt: now.Add(time.Minute), AssignmentExpiresAt: now.Add(time.Hour)},
			Payload:   json.RawMessage(`{}`),
		}
	}
	running, offered := spec("running-1"), spec("offered-1")
	if err := store.Create(Record{Spec: running, State: domain.StateRunning, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(Record{Spec: offered, State: domain.StateOffered, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	handlers := NewRegistry()
	if err := handlers.Register(successHandler{}); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 2048})
	engine, err := NewEngine("worker-1", []string{"action.execute"}, handlers, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(context.Background()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := reopened.Get(running.Key())
	if err != nil || failed.State != domain.StateFailed || failed.Result == nil ||
		failed.Result.State != domain.StateFailed || failed.Result.ErrorCode != "capacity_reduced" ||
		failed.Result.WorkloadID != running.WorkloadID || failed.Result.AttemptID != running.AttemptID {
		t.Fatalf("running record after recovery=%+v result=%+v err=%v", failed, failed.Result, err)
	}
	expired, err := reopened.Get(offered.Key())
	if err != nil || expired.State != domain.StateExpired || expired.Result != nil {
		t.Fatalf("offered record after recovery=%+v err=%v", expired, err)
	}

	if err := governor.Reserve("next", domain.Resources{MemoryBytes: 2048}); err != nil {
		t.Fatalf("capacity after recovery: %v", err)
	}
}
