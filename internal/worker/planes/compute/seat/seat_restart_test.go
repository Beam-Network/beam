package seat

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type leftoverRunner struct {
	mu      sync.Mutex
	removed []string
	refuse  error
}

func (r *leftoverRunner) Execute(context.Context, computehost.SandboxExecution) (computehost.SandboxResult, error) {
	return computehost.SandboxResult{}, errors.New("no sandbox here")
}

func (r *leftoverRunner) RemoveWorkloadContainers(_ context.Context, workloadID, attemptID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, workloadID+"/"+attemptID)
	return r.refuse
}

func restartSeat(t *testing.T, runner *leftoverRunner, restored bool) (domain.Spec, *SeatHandler) {
	t.Helper()
	scratch := t.TempDir()
	handler, err := NewSeatHandler(SeatConfig{Config: computehost.Config{ScratchRoot: scratch, RegistryHosts: []string{"127.0.0.1"},
		SandboxRunner: runner}})
	if err != nil {
		t.Fatal(err)
	}
	if restored {
		directory := runseat.SeatDirectory(scratch, "att_seat")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "host.json"), []byte(`{"handled":0,"last_seq":0,"events":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	slot := runseat.SlotAction{Slot: "train", Package: "@beam/train", Version: "1.0.0", ArtifactSHA256: strings.Repeat("a", 64),
		RegistryArtifact: contracts.ActionRegistryArtifact{URL: "http://127.0.0.1:1/action"}, ImagePull: true,
		Sandbox: contracts.ActionSandbox{Runtime: computehost.SandboxOCI, OCIImage: "registry.example/train@sha256:" + strings.Repeat("b", 64)}}
	payload, _ := json.Marshal(runseat.Seat{RunID: "drun_1", SeatID: "seat_1", AttemptID: "att_seat", Lifetime: "task", Slots: []runseat.SlotAction{slot}})
	return domain.Spec{WorkloadID: "wl_seat", AttemptID: "att_seat", Kind: domain.KindRunSeat, Payload: payload}, handler
}

func runRestartSeat(t *testing.T, handler *SeatHandler, spec domain.Spec) error {
	t.Helper()
	ctx := workloadcheckpoint.WithManager(context.Background(),
		&domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}, func(domain.Checkpoint) error { return nil })
	_, err := handler.Execute(ctx, spec)
	return err
}

func TestRestartedSeatRemovesItsEarlierContainers(t *testing.T) {
	runner := &leftoverRunner{}
	spec, handler := restartSeat(t, runner, true)
	if err := runRestartSeat(t, handler, spec); err == nil || !strings.Contains(err.Error(), "artifact_unavailable") {
		t.Fatalf("the seat goes on to its setup: %v", err)
	}
	if len(runner.removed) != 1 || runner.removed[0] != "wl_seat/att_seat" {
		t.Fatalf("removed %v, want the seat's attempt", runner.removed)
	}

	first := &leftoverRunner{}
	spec, handler = restartSeat(t, first, false)
	_ = runRestartSeat(t, handler, spec)
	if len(first.removed) != 0 {
		t.Fatalf("a first start removed %v", first.removed)
	}

	refused := &leftoverRunner{refuse: errors.New("the daemon is down")}
	spec, handler = restartSeat(t, refused, true)
	err := runRestartSeat(t, handler, spec)
	var failure *seatFailure
	if !errors.As(err, &failure) || failure.code != "sandbox_failed" || !failure.retryable {
		t.Fatalf("a failed removal: %v", err)
	}
}
