package runs

import (
	"context"
	"encoding/json"
	"log"
	"slices"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (r *RunConnector) producedLocked(details workspaceLegDetails) *runcontrol.ArtifactDigest {
	output := details.Output
	if output == nil || len(details.Seats) != 1 {
		return nil
	}
	key := runSeatKey(details.RunID, details.Seats[0].SeatID)
	index := slices.IndexFunc(r.deliveries[key], func(delivery workspaceDelivery) bool { return delivery.transferID == details.TransferID })
	if index < 0 {
		return nil
	}
	delivery := r.deliveries[key][index]
	if delivery.port != output.Port || !workspaceOutputNames(*output, delivery.result) {
		return nil
	}
	for _, produced := range r.produced[key] {
		if produced.result == delivery.result && produced.port == delivery.port && sameShard(produced.shard, delivery.shard) {
			artifact := produced.artifact
			return &artifact
		}
	}
	return nil
}

func sameShard(left, right *int64) bool {
	return (left == nil && right == nil) || (left != nil && right != nil && *left == *right)
}

func workspaceOutputNames(output workspaceLegOutput, result outputResult) bool {
	if output.InvocationID != nil {
		return result.invocationID == *output.InvocationID
	}
	var part runcontrol.Part
	if output.Part != nil {
		part = *output.Part
	}
	return result.invocationID == "" && *output.Occurrence == result.occurrence && part == result.part
}

func (r *RunConnector) noteProduced(ctx context.Context, runID, seatID string, produced []workspaceProduced) {
	if len(produced) == 0 {
		return
	}
	key := runSeatKey(runID, seatID)
	r.mu.Lock()
	r.produced[key] = latest(append(r.produced[key], produced...), workspaceProducedPerSeat)
	ready := r.readyLocked(runID, seatID)
	r.mu.Unlock()
	r.dispatchReady(ctx, ready)
}

func (r *RunConnector) noteDeliveries(ctx context.Context, runID, seatID string, deliveries []workspaceDelivery) {
	if len(deliveries) == 0 {
		return
	}
	key := runSeatKey(runID, seatID)
	r.mu.Lock()
	if _, held := r.seats[key]; !held {
		r.mu.Unlock()
		return
	}
	r.deliveries[key] = latest(append(r.deliveries[key], deliveries...), workspaceProducedPerSeat)
	ready := r.readyLocked(runID, seatID)
	r.mu.Unlock()
	r.dispatchReady(ctx, ready)
}

func (r *RunConnector) readyLocked(runID, seatID string) []*runWorkspaceLeg {
	var ready []*runWorkspaceLeg
	for _, leg := range r.workspaces {
		details := leg.offer.Details
		if leg.artifact != nil || details.RunID != runID || details.Seats[0].SeatID != seatID {
			continue
		}
		if artifact := r.producedLocked(details); artifact != nil {
			leg.artifact = artifact
			ready = append(ready, leg)
		}
	}
	return ready
}

func latest[T any](list []T, bound int) []T {
	if len(list) > bound {
		return list[len(list)-bound:]
	}
	return list
}

func deliveriesOf(outputs []runcontrol.OutputDeliveries, result outputResult) []workspaceDelivery {
	var deliveries []workspaceDelivery
	for _, output := range outputs {
		for _, delivery := range output.Deliveries {
			if delivery.Transport == runcontrol.TransportTR && delivery.TransferID != "" {
				deliveries = append(deliveries, workspaceDelivery{transferID: delivery.TransferID, result: result, port: output.Port, shard: output.Shard})
			}
		}
	}
	return deliveries
}

func signalResult(frame json.RawMessage) (outputResult, bool) {
	switch frameType(frame) {
	case runcontrol.FrameStepOpen:
		var open runcontrol.FrameStepOpenMessage
		if json.Unmarshal(frame, &open) != nil {
			return outputResult{}, false
		}
		result := outputResult{occurrence: open.StepRef}
		if open.Part != nil {
			result.part = *open.Part
		}
		return result, true
	case runcontrol.FrameMergeRequest:
		var request runcontrol.FrameMergeRequestMessage
		if json.Unmarshal(frame, &request) != nil {
			return outputResult{}, false
		}
		return outputResult{occurrence: request.StepRef, merge: true, nodeID: request.NodeID}, true
	}
	return outputResult{}, false
}

func (r *RunConnector) dispatchReady(ctx context.Context, ready []*runWorkspaceLeg) {
	if len(ready) > 0 {
		r.goSafe("workspace_dispatch", func() { r.dispatchLegs(ctx, ready) })
	}
}

func (r *RunConnector) dispatchLegs(ctx context.Context, ready []*runWorkspaceLeg) {
	for _, leg := range ready {
		if err := r.dispatchWorkspace(ctx, leg); err != nil {
			log.Printf("dispatch action.workspace leg %s: %v", leg.offer.WorkloadID, err)
			r.mu.Lock()
			if r.workspaces[leg.offer.WorkloadID] == leg {
				delete(r.workspaces, leg.offer.WorkloadID)
			}
			r.mu.Unlock()
			r.cancelParts(ctx, leg, "refused")
			detail := clip(err.Error(), 1024)
			r.goSafe("workspace_close", func() {
				r.closeWorkspace(ctx, leg, &contracts.RoomWorkloadFailure{Origin: "orchestrator", Code: "workspace_unavailable", Retryable: true, Detail: &detail})
			})
		}
	}
}

func producedOf(event runseat.Event) []workspaceProduced {
	if event.Kind == runseat.EventTaskResult && event.TaskResult != nil && event.TaskResult.Failure == nil {
		var produced []workspaceProduced
		for _, output := range event.TaskResult.Outputs {
			produced = append(produced, workspaceProduced{result: outputResult{invocationID: event.TaskResult.InvocationID}, port: output.Port, artifact: output.Artifact})
		}
		return produced
	}
	if event.Kind != runseat.EventFrame || event.Frame == nil {
		return nil
	}
	var result outputResult
	switch frameType(event.Frame.Frame) {
	case runcontrol.FrameStepResult:
		var frame runcontrol.FrameStepResultMessage
		if json.Unmarshal(event.Frame.Frame, &frame) != nil {
			return nil
		}
		result.occurrence = frame.StepRef
		if event.Frame.Part != nil {
			result.part = *event.Frame.Part
		}
	case runcontrol.FrameMergeResult:
		var frame runcontrol.FrameMergeResultMessage
		if json.Unmarshal(event.Frame.Frame, &frame) != nil {
			return nil
		}
		result = outputResult{occurrence: frame.StepRef, merge: true, nodeID: fallback(event.Frame.NodeID, frame.NodeID)}
	default:
		return nil
	}
	var produced []workspaceProduced
	for _, output := range event.Frame.Artifacts {
		if output.Port != "" {
			produced = append(produced, workspaceProduced{result: result, port: output.Port, shard: output.Shard, artifact: output.Artifact})
		}
	}
	return produced
}
