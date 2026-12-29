package seat

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type seatTasks struct {
	host *seatHost

	mu       sync.Mutex
	current  *taskRun
	stopping bool

	failure *seatFailure
}

type taskRun struct {
	invocationID string
	cancel       context.CancelFunc
	forced       atomic.Bool

	stopped atomic.Bool
	done    chan struct{}
}

func (r *taskRun) cancelAfter(graceSeconds int64) {
	grace := time.Duration(min(max(graceSeconds, 0), runcontrol.MaxCancelGraceSeconds)) * time.Second
	time.AfterFunc(grace, func() {
		select {
		case <-r.done:
		default:
			r.forced.Store(true)
			r.cancel()
		}
	})
}

func (t *seatTasks) start(ctx context.Context) *seatFailure {
	t.host.markReady(ctx, nil)
	return nil
}

func (t *seatTasks) handle(ctx context.Context, message runseat.Message) {
	switch message.Type {
	case runseat.MessageTaskInvoke:
		if message.TaskInvoke == nil {
			log.Printf("run seat %s: task_invoke without its message", t.host.seat.SeatID)
			return
		}
		t.invoke(ctx, *message.TaskInvoke, message.Peers)
	case runseat.MessageTaskCancel:
		if message.TaskCancel == nil {
			return
		}
		t.mu.Lock()
		run := t.current
		t.mu.Unlock()
		if run != nil && slices.Contains(message.TaskCancel.InvocationIDs, run.invocationID) {
			run.cancelAfter(message.TaskCancel.GraceSeconds)
		}
	case runseat.MessageTaskStop:
		if message.TaskStop == nil {
			return
		}
		t.mu.Lock()
		run := t.current
		t.mu.Unlock()
		if run != nil && slices.Contains(message.TaskStop.InvocationIDs, run.invocationID) {
			run.stopped.Store(true)
		}
	default:
		log.Printf("run seat %s: %s ignored by a task seat", t.host.seat.SeatID, message.Type)
	}
}

func (t *seatTasks) invoke(ctx context.Context, invoke runcontrol.TaskInvoke, peers []runseat.Peer) {
	t.mu.Lock()
	if t.stopping || t.current != nil {
		t.mu.Unlock()

		t.host.emit(ctx, runseat.Event{Kind: runseat.EventTaskResult, TaskResult: &runseat.TaskResult{
			StepRef: invoke.StepRef, InvocationID: invoke.InvocationID, Outputs: []runcontrol.PortArtifact{},
			Metrics: map[string]float64{}, Failure: failf("internal_error", true, "the seat is busy or stopping").taskFailure(),
		}}, false)
		return
	}
	runContext, cancel := context.WithCancel(ctx)
	run := &taskRun{invocationID: invoke.InvocationID, cancel: cancel, done: make(chan struct{})}
	t.current = run
	t.mu.Unlock()
	t.host.setRunning(&runningInvocation{StepRef: invoke.StepRef, InvocationID: invoke.InvocationID})
	t.host.setStatus(seatBusy)
	go func() {
		started := time.Now()
		outputs, metrics, units, failure := t.host.runInvocation(runContext, invoke, peers, run.stopped.Load)
		cancel()
		t.mu.Lock()
		failed := t.failure
		t.mu.Unlock()
		switch {
		case failed != nil:

			failure = failed
		case failure != nil && run.forced.Load():
			failure = failf("cancel_forced", false, "the invocation outlived its cancel grace")
		}
		result := &runseat.TaskResult{StepRef: invoke.StepRef, InvocationID: invoke.InvocationID,
			Outputs: outputs, Metrics: metrics, Units: units, WallSeconds: time.Since(started).Seconds()}
		if failure != nil {
			result.Outputs, result.Metrics, result.Units = []runcontrol.PortArtifact{}, map[string]float64{}, 0
			result.Failure = failure.taskFailure()
		}
		t.host.setRunning(nil)
		t.host.emit(ctx, runseat.Event{Kind: runseat.EventTaskResult, TaskResult: result}, false)
		t.mu.Lock()
		t.current = nil

		stopping, failed := t.stopping, t.failure
		t.mu.Unlock()
		close(run.done)
		if failed != nil {
			t.leave(ctx, failed)
		} else if stopping {
			t.host.end(nil)
		} else {
			t.host.setStatus(seatIdle)
		}
	}()
}

func (t *seatTasks) stop(ctx context.Context, stop runcontrol.SeatStop) {
	t.mu.Lock()
	t.stopping = true
	run := t.current
	t.mu.Unlock()
	if run == nil {
		t.host.end(nil)
		return
	}
	run.cancelAfter(stop.GraceSeconds)
}

func (t *seatTasks) fail(ctx context.Context, failure *seatFailure) {
	t.mu.Lock()
	run := t.current
	if t.failure != nil || (t.stopping && run == nil) {
		t.mu.Unlock()
		return
	}
	t.failure, t.stopping = failure, true
	t.mu.Unlock()
	if run == nil {
		t.leave(ctx, failure)
		return
	}
	run.cancel()
}

func (t *seatTasks) leave(ctx context.Context, failure *seatFailure) {
	t.host.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed", Failure: failure.failure()}}, false)
	t.host.end(failure)
}

func (t *seatTasks) kill() {
	t.mu.Lock()
	run := t.current
	t.mu.Unlock()
	if run != nil {
		run.cancel()
	}
}

func taskContext(invoke runcontrol.TaskInvoke, weights map[string][]float64) map[string]any {
	values := map[string]any{"member_index": invoke.Context.MemberIndex,
		"cohort_size": invoke.Context.CohortSize, "config_version": invoke.Context.ConfigVersion}
	if len(invoke.Context.Item) > 0 {
		values["item"] = invoke.Context.Item
	}
	if invoke.Context.Part != nil {
		values["part"] = invoke.Context.Part
	}
	if invoke.Context.Shape != nil {
		values["shape"] = invoke.Context.Shape
	}
	if invoke.NodeID != "" {
		values["node_id"] = invoke.NodeID
	}
	if len(weights) > 0 {
		values["weights"] = weights
	}
	return values
}

func (s *seatHost) runInvocation(ctx context.Context, invoke runcontrol.TaskInvoke, peers []runseat.Peer, stopped func() bool) ([]runcontrol.PortArtifact, map[string]float64, int64, *seatFailure) {
	slot, ok := s.slot(invoke.Slot)
	if !ok {
		return nil, nil, 0, failf("internal_error", false, "slot %s is not on this seat", invoke.Slot)
	}
	deadline := time.Now().Add(seatInputWait)
	if invoke.DeadlineAt != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, *invoke.DeadlineAt); err == nil {
			deadline = parsed
		}
	}
	workspace, err := os.MkdirTemp(s.directory, "invocation-*")
	if err != nil {
		return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
	}

	var staged []func()
	defer func() {
		_ = os.RemoveAll(workspace)
		for _, release := range staged {
			release()
		}
	}()
	for _, directory := range []string{workspace, filepath.Join(workspace, "inputs"), filepath.Join(workspace, "outputs"), filepath.Join(workspace, "rpc")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
		}
		if os.Getuid() == 0 {

			if err := os.Chown(directory, computehost.SandboxNobodyID, computehost.SandboxNobodyID); err != nil {
				return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
			}
		}
	}

	input := map[string]any{}
	weights := map[string][]float64{}
	for _, port := range slot.Consumes {
		if !seatNamePattern.MatchString(port.Port) {
			return nil, nil, 0, failf("internal_error", false, "invalid port name %q", port.Port)
		}
		var refs []runcontrol.ArtifactRef
		var portWeights []float64
		weighted := false
		for _, given := range invoke.Inputs {
			if given.Port == port.Port {
				for index := range given.Artifacts {

					weight := 1.0
					if index < len(given.Weights) {
						weight = given.Weights[index]
					}
					portWeights = append(portWeights, weight)
				}
				weighted = weighted || len(given.Weights) > 0
				refs = append(refs, given.Artifacts...)
			}
		}
		key := computehost.Fallback(port.ActionPort, port.Port)
		if weighted {
			weights[key] = portWeights
		}
		if len(refs) == 0 {
			if port.Cardinality == "many" {
				input[key] = []any{}
			}
			continue
		}
		directory := filepath.Join(workspace, "inputs", port.Port)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
		}
		values := make([]any, 0, len(refs))
		for _, ref := range refs {
			stored, failure := s.fetchArtifact(ctx, ref, peers, deadline)
			if failure != nil {
				return nil, nil, 0, failure
			}
			digest := filepath.Base(stored)
			target := filepath.Join(directory, digest)

			if err := s.copyStagedInput(stored, target, &staged); err != nil {
				return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
			}
			if port.Kind == "json" {
				var value any
				encoded, err := os.ReadFile(target)
				if err != nil || json.Unmarshal(encoded, &value) != nil {
					return nil, nil, 0, failf("input_unavailable", false, "port %s: artifact %s is not JSON", port.Port, digest)
				}
				values = append(values, value)
			} else {
				values = append(values, "/workspace/inputs/"+port.Port+"/"+digest)
			}
		}
		if port.Cardinality == "many" {
			input[key] = values
		} else {
			input[key] = values[0]
		}
	}
	invocationContext := taskContext(invoke, weights)
	for key, value := range invocationContext {
		input[key] = value
	}
	config := invoke.Config
	if len(config) == 0 {
		config = json.RawMessage("null")
	}

	request := map[string]any{
		"abi_version": "beam.action/1", "task_id": invoke.InvocationID,
		"input": input, "config": config, "context": invocationContext, "weights": weights,
		"host_rpc_directory": "/workspace/rpc",
	}
	if err := computehost.WriteAtomicJSON(filepath.Join(workspace, "request.json"), request); err != nil {
		return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
	}

	action := slotAction(s.seat, slot)
	action.TaskID = invoke.InvocationID
	host, err := computehost.NewHostRPC(s.spec, action, workspace, computehost.HostRPCConfig{
		HTTPClient: s.actions.Config.HTTPClient, ControlHosts: s.actions.Config.ControlHosts,
		Progress: func(report computehost.ProgressReport) { s.noteProgress(invoke.InvocationID, report) },
		Stopped:  stopped,
	})
	if err != nil {
		return nil, nil, 0, failf("sandbox_failed", false, "%v", err)
	}
	timeout := s.actions.ExecutionTimeout(action)
	if invoke.DeadlineAt != nil {
		timeout = max(min(timeout, time.Until(deadline)), time.Second)
	}
	executionContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	hostContext, stopHost := context.WithCancel(executionContext)
	hostErrors := make(chan error, 1)
	go func() { hostErrors <- host.ServeFilesystem(hostContext, filepath.Join(workspace, "rpc")) }()
	execution := s.sandbox(slot, workspace, timeout)

	execution.ResultOptional = true
	sandboxResult, runErr := s.actions.Runner.Execute(executionContext, execution)
	stopHost()
	select {
	case <-hostErrors:
	case <-time.After(time.Second):
	}
	if runErr != nil {
		var exit *exec.ExitError
		var failed *computehost.ActionFailedError
		var result *computehost.SandboxResultError
		switch {
		case ctx.Err() != nil || executionContext.Err() != nil:
			return nil, nil, 0, failf("sandbox_failed", true, "%v", runErr)
		case errors.As(runErr, &failed):

			return nil, nil, 0, failf("action_exit_nonzero", failed.Retryable, "%v", runErr)
		case errors.As(runErr, &exit):
			return nil, nil, 0, failf("action_exit_nonzero", false, "%v", runErr)
		case errors.As(runErr, &result):
			return nil, nil, 0, failf("output_unavailable", false, "%v", runErr)
		}
		return nil, nil, 0, failf("sandbox_failed", true, "%v", runErr)
	}

	var result map[string]json.RawMessage
	_ = json.Unmarshal(sandboxResult.Result, &result)
	metrics := map[string]float64{}
	var reported map[string]any
	if json.Unmarshal(result["metrics"], &reported) == nil {
		for name, value := range reported {
			if number, ok := value.(float64); ok {
				metrics[name] = number
			}
		}
	}
	var units float64
	_ = json.Unmarshal(result["units"], &units)
	outputs := []runcontrol.PortArtifact{}
	held := map[heldOutput]runcontrol.ArtifactDigest{}
	for _, port := range slot.Produces {
		actionPort := computehost.Fallback(port.ActionPort, port.Port)
		if !seatNamePattern.MatchString(actionPort) {
			return nil, nil, 0, failf("internal_error", false, "invalid port name %q", actionPort)
		}
		file := filepath.Join(workspace, "outputs", actionPort)
		mediaType := "application/octet-stream"
		if strings.Contains(port.Format, "/") {
			mediaType = port.Format
		}
		present := false
		if port.Kind == "json" {
			value, ok := result[actionPort]
			if ok && string(value) != "null" {
				if err := os.WriteFile(file, value, 0o600); err != nil {
					return nil, nil, 0, failf("sandbox_failed", true, "%v", err)
				}
				var fields map[string]any
				if json.Unmarshal(value, &fields) == nil {
					for name, field := range fields {
						if number, ok := field.(float64); ok {
							metrics[port.Port+"."+name] = number
						}
					}
				}
				present, mediaType = true, "application/json"
			}
		} else if info, err := os.Lstat(file); err == nil && (info.Mode().IsRegular() || info.IsDir()) {

			present = true
		}
		if !present {
			if port.Optional {
				continue
			}
			return nil, nil, 0, failf("output_unavailable", false, "output %s was not produced", port.Port)
		}
		digest, size, packed, err := s.storeOutput(file, true)
		if err != nil {
			return nil, nil, 0, failf("output_unavailable", false, "output %s: %v", port.Port, err)
		}
		if packed != "" {
			mediaType = packed
		}
		artifact := runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: size, MediaType: mediaType}
		outputs = append(outputs, runcontrol.PortArtifact{Port: port.Port, Artifact: artifact})
		held[heldKey(port.Port, nil)] = artifact
	}

	if err := s.deliver(ctx, held, invoke.Outputs, peers); err != nil {
		return nil, nil, 0, failf("transfer_failed", true, "%v", err)
	}
	return outputs, metrics, int64(units), nil
}
