package roomworkloads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type refusalSink struct {
	recordingSink
	results []contracts.RoomWorkloadProvisioningResultWire
	err     error
}

func (s *refusalSink) SubmitRoomWorkloadProvisioningResult(_ context.Context, value contracts.RoomWorkloadProvisioningResultWire) error {
	s.results = append(s.results, value)
	return s.err
}

func TestOfferWithoutAWorkerIsRefused(t *testing.T) {
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: time.Now}, workers,
		idleControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := OpenManager(t.TempDir(), dispatcher)
	if err != nil {
		t.Fatal(err)
	}
	sink := &refusalSink{}
	manager.RegisterSink(sink)
	definition := streamDefinition(now, "bob").Workload
	if err := submitOfferedTyped(context.Background(), manager, manager.stream, definition); err != nil {
		t.Fatalf("refused offer: %v", err)
	}
	if len(sink.results) != 1 {
		t.Fatalf("provisioning results %+v, want one", sink.results)
	}
	result := sink.results[0]
	if result.Admitted || result.WorkerID != nil || result.Reason == nil || *result.Reason != contracts.RoomWorkloadRefusedNoCapacity ||
		result.WorkloadID != "workload-1" || result.UnitID != "unit-1" || result.Epoch != 2 || result.Attempt != 1 || result.ProvisioningID == "" {
		t.Fatalf("refusal %+v", result)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if worker, present := wire["worker_id"]; !present || worker != nil {
		t.Fatalf("worker_id on the wire is %v, want null", worker)
	}
	if len(manager.stream.Records()) != 0 {
		t.Fatal("a refused offer leaves no record")
	}

	sink.err = errors.New("BeamCore rejected room_workload_provisioning_result")
	if err := submitOfferedTyped(context.Background(), manager, manager.stream, definition); err == nil {
		t.Fatal("an offer whose refusal BeamCore does not take must fail as before")
	}
}

func TestOfferRefusalReasons(t *testing.T) {
	for _, entry := range []struct {
		err  error
		want string
	}{{nil, ""}, {errors.New("redeem source path"), ""}, {fmt.Errorf("dispatch: %w: insufficient resource capacity", dispatch.ErrAdmissionRejected), contracts.RoomWorkloadRefusedNoCapacity},
		{ErrMediaWithheld, contracts.RoomWorkloadRefusedDraining},
		{ErrMediaStopped, contracts.RoomWorkloadRefusedDraining}} {
		if got := offerRefusal(entry.err); got != entry.want {
			t.Errorf("offerRefusal(%v) = %q, want %q", entry.err, got, entry.want)
		}
	}
}
