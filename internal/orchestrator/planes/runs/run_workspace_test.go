package runs

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func deliveryRun() *RunConnector {
	return &RunConnector{seats: map[string]*runSeat{runSeatKey("drun_dl", "s0"): {runID: "drun_dl", seatID: "s0", attemptID: "s0-a1"}},
		workspaces: map[string]*runWorkspaceLeg{}, produced: map[string][]workspaceProduced{}, deliveries: map[string][]workspaceDelivery{}}
}

var deliveryStep = runcontrol.StepRef{Phase: "round", Round: 1, StepID: "round-2-all-reduce"}

func digestOf(letter string) runcontrol.ArtifactDigest {
	return runcontrol.ArtifactDigest{SHA256: strings.Repeat(letter, 64), SizeBytes: 65536, MediaType: "application/octet-stream"}
}

func frameJSON(t *testing.T, frame map[string]any) json.RawMessage {
	t.Helper()
	frame["phase"], frame["round"], frame["step_id"] = deliveryStep.Phase, deliveryStep.Round, deliveryStep.StepID
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func trOutputs(port, transferID string) []runcontrol.OutputDeliveries {
	return []runcontrol.OutputDeliveries{{Port: port, Deliveries: []runcontrol.Delivery{
		{Transport: runcontrol.TransportExchange, To: []runcontrol.Endpoint{{Kind: "seat", SeatID: "s1"}}},
		{Transport: runcontrol.TransportTR, TransferID: transferID, To: []runcontrol.Endpoint{{Kind: "seat", SeatID: "s2"}}},
	}}}
}

func relay(t *testing.T, run *RunConnector, frame json.RawMessage, outputs []runcontrol.OutputDeliveries) {
	t.Helper()
	result, asks := signalResult(frame)
	if !asks {
		t.Fatalf("frame %s asks for no result", frame)
	}
	run.noteDeliveries(context.Background(), "drun_dl", "s0", deliveriesOf(outputs, result))
}

func report(run *RunConnector, event runseat.Event) {
	run.noteProduced(context.Background(), "drun_dl", "s0", producedOf(event))
}

func stepResult(t *testing.T, artifact runcontrol.ArtifactDigest) runseat.Event {
	return runseat.Event{Kind: runseat.EventFrame, Frame: &runseat.FrameEvent{Frame: frameJSON(t, map[string]any{"type": runcontrol.FrameStepResult}),
		Duty: "contribute", Artifacts: []runseat.OutputArtifact{{Port: "weights", Artifact: artifact}}}}
}

func mergeResult(t *testing.T, nodeID string, artifact runcontrol.ArtifactDigest) runseat.Event {
	return runseat.Event{Kind: runseat.EventFrame, Frame: &runseat.FrameEvent{Frame: frameJSON(t, map[string]any{"type": runcontrol.FrameMergeResult, "object": "weights", "node_id": nodeID}),
		NodeID: nodeID, Artifacts: []runseat.OutputArtifact{{Port: "weights", Artifact: artifact}}}}
}

func readLeg(transferID string, output workspaceLegOutput) workspaceLegDetails {
	return workspaceLegDetails{RunID: "drun_dl", TransferID: transferID, Direction: runseat.WorkspaceRead,
		Seats: []workspaceLegSeat{{SeatID: "s0", AttemptID: "s0-a1"}}, Output: &output}
}

func occurrenceOutput(port string) workspaceLegOutput {
	step := deliveryStep
	return workspaceLegOutput{Occurrence: &step, Port: port}
}

func resolved(run *RunConnector, details workspaceLegDetails) string {
	run.mu.Lock()
	defer run.mu.Unlock()
	if artifact := run.producedLocked(details); artifact != nil {
		return artifact.SHA256[:1]
	}
	return ""
}

func TestDeliveryReadCarriesTheResultOfTheMessageNamingItsTransfer(t *testing.T) {
	run := deliveryRun()
	relay(t, run, frameJSON(t, map[string]any{"type": runcontrol.FrameStepOpen, "duty": "contribute", "inputs": []any{}}), trOutputs("weights", "rtx_contribution"))
	report(run, stepResult(t, digestOf("a")))
	relay(t, run, frameJSON(t, map[string]any{"type": runcontrol.FrameMergeRequest, "object": "weights", "node_id": "r1-round-2-all-reduce-m0x0"}), trOutputs("weights", "rtx_merge"))

	merge := readLeg("rtx_merge", occurrenceOutput("weights"))
	if got := resolved(run, merge); got != "" {
		t.Fatalf("the merge result's read resolved to %q before the merge result was reported", got)
	}
	report(run, mergeResult(t, "r1-round-2-all-reduce-m0x0", digestOf("b")))
	if got := resolved(run, merge); got != "b" {
		t.Fatalf("the merge result's read carries %q, want the merge result b", got)
	}
	if got := resolved(run, readLeg("rtx_contribution", occurrenceOutput("weights"))); got != "a" {
		t.Fatalf("the contribution's read carries %q, want the contribution a", got)
	}
}

func TestDeliveryReadTellsMergeNodesApart(t *testing.T) {
	run := deliveryRun()
	relay(t, run, frameJSON(t, map[string]any{"type": runcontrol.FrameMergeRequest, "object": "weights", "node_id": "r1-m0x0"}), trOutputs("weights", "rtx_m0x0"))
	relay(t, run, frameJSON(t, map[string]any{"type": runcontrol.FrameMergeRequest, "object": "weights", "node_id": "r1-m0x1"}), trOutputs("weights", "rtx_m0x1"))
	report(run, mergeResult(t, "r1-m0x1", digestOf("d")))
	report(run, mergeResult(t, "r1-m0x0", digestOf("c")))
	if got := resolved(run, readLeg("rtx_m0x0", occurrenceOutput("weights"))); got != "c" {
		t.Fatalf("node m0x0's read carries %q, want c", got)
	}
	if got := resolved(run, readLeg("rtx_m0x1", occurrenceOutput("weights"))); got != "d" {
		t.Fatalf("node m0x1's read carries %q, want d", got)
	}
}

func TestDeliveryReadNeedsTheMessageNamingItsTransfer(t *testing.T) {
	run := deliveryRun()
	report(run, stepResult(t, digestOf("a")))
	if got := resolved(run, readLeg("rtx_unnamed", occurrenceOutput("weights"))); got != "" {
		t.Fatalf("a read no message named resolved to %q", got)
	}
	relay(t, run, frameJSON(t, map[string]any{"type": runcontrol.FrameStepOpen, "duty": "contribute", "inputs": []any{}}), trOutputs("weights", "rtx_named"))
	if got := resolved(run, readLeg("rtx_named", occurrenceOutput("grads"))); got != "" {
		t.Fatalf("a read of another port resolved to %q", got)
	}
	other := deliveryStep
	other.Round = 2
	if got := resolved(run, readLeg("rtx_named", workspaceLegOutput{Occurrence: &other, Port: "weights"})); got != "" {
		t.Fatalf("a read naming another occurrence resolved to %q", got)
	}
	if got := resolved(run, readLeg("rtx_named", occurrenceOutput("weights"))); got != "a" {
		t.Fatalf("the named read carries %q, want a", got)
	}
}

func TestDeliveryReadOfATask(t *testing.T) {
	run := deliveryRun()
	run.noteDeliveries(context.Background(), "drun_dl", "s0", deliveriesOf(trOutputs("weights", "rtx_task"), outputResult{invocationID: "inv_1"}))
	run.noteProduced(context.Background(), "drun_dl", "s0", producedOf(runseat.Event{Kind: runseat.EventTaskResult,
		TaskResult: &runseat.TaskResult{StepRef: deliveryStep, InvocationID: "inv_1", Outputs: []runcontrol.PortArtifact{{Port: "weights", Artifact: digestOf("e")}}}}))
	invocation := "inv_1"
	if got := resolved(run, readLeg("rtx_task", workspaceLegOutput{InvocationID: &invocation, Port: "weights"})); got != "e" {
		t.Fatalf("the task's read carries %q, want e", got)
	}
}

func TestWaitingDeliveryReadIsResolvedOnTheResult(t *testing.T) {
	run := deliveryRun()
	leg := &runWorkspaceLeg{offer: workspaceLegOffer{WorkloadID: "rtx_merge.read", Details: readLeg("rtx_merge", occurrenceOutput("weights"))}}
	run.workspaces[leg.offer.WorkloadID] = leg
	result, _ := signalResult(frameJSON(t, map[string]any{"type": runcontrol.FrameMergeRequest, "object": "weights", "node_id": "r1-m0x0"}))
	run.mu.Lock()
	run.deliveries[runSeatKey("drun_dl", "s0")] = deliveriesOf(trOutputs("weights", "rtx_merge"), result)
	if ready := run.readyLocked("drun_dl", "s0"); len(ready) != 0 {
		t.Fatalf("%d reads ready before the merge result", len(ready))
	}
	run.produced[runSeatKey("drun_dl", "s0")] = producedOf(mergeResult(t, "r1-m0x0", digestOf("b")))
	ready := run.readyLocked("drun_dl", "s0")
	run.mu.Unlock()
	if len(ready) != 1 || ready[0] != leg || leg.artifact == nil || leg.artifact.SHA256 != digestOf("b").SHA256 {
		t.Fatalf("the waiting read was not given the merge result: %d ready, artifact %v", len(ready), leg.artifact)
	}

	run.noteDeliveries(context.Background(), "drun_dl", "s9", deliveriesOf(trOutputs("weights", "rtx_other"), result))
	if _, kept := run.deliveries[runSeatKey("drun_dl", "s9")]; kept {
		t.Fatal("deliveries were kept for a seat not held here")
	}
}

func shardAt(value int64) *int64 { return &value }

func TestDeliveryReadOfAPart(t *testing.T) {
	run := deliveryRun()
	open := frameJSON(t, map[string]any{"type": runcontrol.FrameStepOpen, "duty": "contribute", "inputs": []any{},
		"shards": []any{map[string]any{"shard": 0, "range": []int{0, 4}}, map[string]any{"shard": 1, "range": []int{4, 8}}, map[string]any{"shard": 2, "range": []int{8, 12}}}})
	outputs := []runcontrol.OutputDeliveries{}
	for shard := range int64(3) {
		outputs = append(outputs, runcontrol.OutputDeliveries{Port: "weights", Shard: shardAt(shard), Deliveries: []runcontrol.Delivery{
			{Transport: runcontrol.TransportTR, TransferID: "rtx_part" + strconv.FormatInt(shard, 10), To: []runcontrol.Endpoint{{Kind: "seat", SeatID: "s" + strconv.FormatInt(shard+1, 10)}}}}})
	}
	relay(t, run, open, outputs)
	report(run, runseat.Event{Kind: runseat.EventFrame, Frame: &runseat.FrameEvent{Frame: frameJSON(t, map[string]any{"type": runcontrol.FrameStepResult}),
		Duty: "contribute", Artifacts: []runseat.OutputArtifact{{Port: "weights", Shard: shardAt(1), Artifact: digestOf("b")}, {Port: "weights", Shard: shardAt(0), Artifact: digestOf("a")}}}})
	if got := resolved(run, readLeg("rtx_part0", occurrenceOutput("weights"))); got != "a" {
		t.Fatalf("part 0's read carries %q, want a", got)
	}
	if got := resolved(run, readLeg("rtx_part1", occurrenceOutput("weights"))); got != "b" {
		t.Fatalf("part 1's read carries %q, want b", got)
	}
	if got := resolved(run, readLeg("rtx_part2", occurrenceOutput("weights"))); got != "" {
		t.Fatalf("part 2's read resolved to %q before the seat reported part 2", got)
	}

	report(run, stepResult(t, digestOf("c")))
	if got := resolved(run, readLeg("rtx_part2", occurrenceOutput("weights"))); got != "" {
		t.Fatalf("part 2's read resolved to the whole contribution %q", got)
	}
}
