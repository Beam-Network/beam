package seat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type stoppableRunner struct {
	reported chan struct{}

	mu      sync.Mutex
	answers []json.RawMessage
}

func (r *stoppableRunner) Execute(ctx context.Context, execution computehost.SandboxExecution) (computehost.SandboxResult, error) {
	rpc := filepath.Join(execution.Workspace, "rpc")
	for step := 1; ; step++ {
		id := fmt.Sprintf("progress-%d", step)
		request := fmt.Sprintf(`{"id":%q,"method":"progress.report","args":{"steps":{"done":%d,"total":1000}}}`, id, step)
		if err := os.WriteFile(filepath.Join(rpc, id+".request.json"), []byte(request), 0o600); err != nil {
			return computehost.SandboxResult{}, err
		}
		var answer struct {
			OK    bool            `json:"ok"`
			Value json.RawMessage `json:"value"`
		}
		for {
			data, err := os.ReadFile(filepath.Join(rpc, id+".response.json"))
			if err == nil && json.Unmarshal(data, &answer) == nil {
				break
			}
			select {
			case <-ctx.Done():
				return computehost.SandboxResult{}, errors.New("action sandbox terminated")
			case <-time.After(5 * time.Millisecond):
			}
		}
		if !answer.OK {
			return computehost.SandboxResult{}, errors.New("progress.report refused")
		}
		r.mu.Lock()
		r.answers = append(r.answers, answer.Value)
		r.mu.Unlock()
		if step == 1 {
			close(r.reported)
		}
		var value struct {
			Stop bool `json:"stop"`
		}
		if json.Unmarshal(answer.Value, &value) == nil && value.Stop {
			break
		}
	}
	if err := os.WriteFile(filepath.Join(execution.Workspace, "outputs", "adapter"), []byte("adapter of the steps done"), 0o600); err != nil {
		return computehost.SandboxResult{}, err
	}
	return computehost.SandboxResult{}, nil
}

func (r *stoppableRunner) RemoveWorkloadContainers(context.Context, string, string) error { return nil }

func TestTaskStopAsksTheActionToFinishAndKeepsItsOutputs(t *testing.T) {
	root := t.TempDir()
	runner := &stoppableRunner{reported: make(chan struct{})}
	slot := runseat.SlotAction{Slot: "train", Package: "@beam/trainer", Version: "1.0.0",
		Sandbox:  contracts.ActionSandbox{Runtime: computehost.SandboxOCI, OCIImage: "registry.example/train@sha256:" + strings.Repeat("c", 64)},
		Produces: []runcontrol.ProducedPort{{Port: "adapter", ActionPort: "adapter", Kind: "artifact", Format: "application/octet-stream"}}}
	host := &seatHost{
		actions: &computehost.Handler{Config: computehost.Config{ScratchRoot: root, MaximumTimeout: time.Minute}, Runner: runner},
		spec: domain.Spec{WorkloadID: "wl_stop", AttemptID: "att_stop", Kind: domain.KindRunSeat,
			Resources: domain.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20, ScratchBytes: 64 << 20}},
		seat:      runseat.Seat{RunID: "drun_stop", SeatID: "seat_stop", AttemptID: "att_stop", Lifetime: "task", Slots: []runseat.SlotAction{slot}},
		directory: runseat.SeatDirectory(root, "att_stop"), workspace: runseat.WorkspaceDirectory(root, "att_stop"),
		inbox: runseat.InboxDirectory(root, "att_stop"), done: make(chan struct{}),
	}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	host.entrypoints = map[string]string{}
	tasks := &seatTasks{host: host}
	host.lifetime = tasks
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if failure := tasks.start(ctx); failure != nil {
		t.Fatal(failure)
	}
	host.handle(ctx, runseat.Message{Type: runseat.MessageTaskInvoke, TaskInvoke: &runcontrol.TaskInvoke{
		StepRef: runcontrol.StepRef{Phase: "round", Round: 1, StepID: "train"}, InvocationID: "inv_stop", Slot: "train"}})

	select {
	case <-runner.reported:
	case <-time.After(10 * time.Second):
		t.Fatal("the action never reported progress")
	}
	stop := func(ids ...string) runseat.Message {
		return runseat.Message{Type: runseat.MessageTaskStop, TaskStop: &runcontrol.TaskStop{SeatID: "seat_stop", InvocationIDs: ids, DeadlineAt: "2026-12-23T10:10:00Z"}}
	}
	host.handle(ctx, stop("inv_other"))
	time.Sleep(50 * time.Millisecond)
	host.handle(ctx, stop("inv_stop"))

	var result *runseat.TaskResult
	deadline := time.Now().Add(10 * time.Second)
	for result == nil && time.Now().Before(deadline) {
		host.mu.Lock()
		for _, event := range host.state.Events {
			if event.Kind == runseat.EventTaskResult {
				result = event.TaskResult
			}
		}
		host.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if result == nil {
		t.Fatal("no task result after the stop")
	}
	if result.Failure != nil {
		t.Fatalf("a stopped task failed: %+v", result.Failure)
	}
	if len(result.Outputs) != 1 || result.Outputs[0].Port != "adapter" || result.Outputs[0].Artifact.SizeBytes != int64(len("adapter of the steps done")) {
		t.Fatalf("outputs %+v, want the adapter", result.Outputs)
	}
	runner.mu.Lock()
	answers := append([]json.RawMessage(nil), runner.answers...)
	runner.mu.Unlock()
	if len(answers) < 2 || len(answers[0]) != 0 || string(answers[len(answers)-1]) != `{"stop":true}` {
		t.Fatalf("progress answers %q, want no value before the stop and {\"stop\":true} after it", answers)
	}
	for _, answer := range answers[:len(answers)-1] {
		if len(answer) != 0 {
			t.Fatalf("an answer before the stop carried %s", answer)
		}
	}
}
