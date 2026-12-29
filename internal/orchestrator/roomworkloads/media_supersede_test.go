package roomworkloads

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkload"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type cancelRecordingControl struct{ cancels []string }

func (c *cancelRecordingControl) Offer(_ context.Context, _ string, spec domain.Spec) (workloadruntime.Decision, error) {
	return workloadruntime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (*cancelRecordingControl) Commit(context.Context, string, domain.Commit) error { return nil }
func (c *cancelRecordingControl) Cancel(_ context.Context, workerID, workloadID, attemptID string) error {
	c.cancels = append(c.cancels, workerID+" "+workloadID+"/"+attemptID)
	return nil
}
func (*cancelRecordingControl) Connected(string) bool                                   { return true }
func (*cancelRecordingControl) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (*cancelRecordingControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }

func TestNewEpochOfferEndsThisOrchestratorsEarlierEpochAttempts(t *testing.T) {
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	control := &cancelRecordingControl{}
	dispatchStore := dispatch.NewMemoryStore()
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: time.Now}, workers, control, dispatchStore)
	if err != nil {
		t.Fatal(err)
	}
	mediaStore := roomworkload.NewMemoryStore[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails],
		contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails], contracts.RoomPathIntent, contracts.RoomPathLease,
		contracts.RoomGenericProgress, contracts.MediaResultDetails]()
	media, err := roomworkload.NewRoomWorkloadService(roomworkload.Config{Now: time.Now}, dispatcher, mediaStore,
		newMediaStrategyWith(newMediaNodes(dispatcher, time.Now)))
	if err != nil {
		t.Fatal(err)
	}
	put := func(workloadID, unitID string, epoch uint64, workerID string) string {
		identity := contracts.RoomWorkloadIdentity{WorkloadID: workloadID, Kind: domain.KindRoomMedia, RoomID: "room-1", UnitID: unitID,
			Epoch: epoch, Attempt: 1, ExpiresAt: now.Add(time.Hour)}
		dispatchID, attemptID := workloadIdentity(identity)
		spec := domain.Spec{WorkloadID: dispatchID, AttemptID: attemptID}
		if err := dispatchStore.Put(dispatch.Record{Source: dispatch.SourceRoomMedia, ExternalID: offerDefinitionID(identity) + "/" + unitID,
			WorkloadKey: spec.Key(), WorkerID: workerID, State: dispatch.StateRunning, Spec: spec, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := mediaStore.Put(record[contracts.MediaUnitDetails, contracts.MediaResultDetails]{
			Definition: roomworkload.RoomWorkloadDefinition[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]]{
				ID: offerDefinitionID(identity), RoomID: "room-1",
				Workload: contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{Identity: identity}},
			Attempts: map[string]roomworkload.RoomAttempt[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails],
				contracts.RoomPathIntent, contracts.RoomPathLease, contracts.RoomGenericProgress, contracts.MediaResultDetails]{
				unitID: {State: roomworkload.AttemptDispatched, WorkerID: workerID, WorkloadKey: spec.Key()}},
			Lifecycle: "running", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		return spec.Key()
	}
	stale := put("mwl_msn_x_sfu-1_g4", "unit-1-a", 1, "worker-2")
	other := put("mwl_msn_x_edge-enam-1_g3", "unit-1-b", 1, "worker-2")
	current := put("mwl_msn_x_sfu-1_g4", "unit-2-c", 2, "worker-1")

	supersedeEarlierEpochs(context.Background(), media, contracts.RoomWorkloadIdentity{WorkloadID: "mwl_msn_x_sfu-1_g4", UnitID: "unit-2-c", Epoch: 2})
	if !slices.Equal(control.cancels, []string{"worker-2 " + stale}) {
		t.Fatalf("cancels %v", control.cancels)
	}
	for key, want := range map[string]dispatch.State{stale: dispatch.StateCancelled, other: dispatch.StateRunning, current: dispatch.StateRunning} {
		if got, _ := dispatcher.Record(key); got.State != want {
			t.Fatalf("%s: %s, want %s", key, got.State, want)
		}
	}

	control.cancels = nil
	dispatchID, attemptID, _ := cutKey(stale)
	resumed := domain.Progress{WorkloadID: dispatchID, AttemptID: attemptID, State: domain.StateRunning, ObservedAt: now}
	if err := dispatcher.HandleProgressContext(context.Background(), "worker-2", resumed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(control.cancels, []string{"worker-2 " + stale}) {
		t.Fatalf("resumed epoch-1 attempt not cancelled: %v", control.cancels)
	}

	control.cancels = nil
	supersedeEarlierEpochs(context.Background(), media, contracts.RoomWorkloadIdentity{WorkloadID: "mwl_msn_x_sfu-1_g4", UnitID: "unit-2-c", Epoch: 2})
	if len(control.cancels) != 0 {
		t.Fatalf("cancels %v", control.cancels)
	}
}

func cutKey(key string) (string, string, bool) {
	for index := len(key) - 1; index >= 0; index-- {
		if key[index] == '/' {
			return key[:index], key[index+1:], true
		}
	}
	return key, "", false
}
