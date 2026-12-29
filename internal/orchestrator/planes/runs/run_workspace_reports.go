package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (r *RunConnector) workspaceLegOf(record dispatch.Record) (*runWorkspaceLeg, *runWorkspacePart) {
	_, workloadID, ok := strings.Cut(record.Spec.Source.Reference, "/")
	if !ok {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	leg := r.workspaces[workloadID]
	if leg == nil {
		return nil, nil
	}
	for _, part := range leg.parts {
		if part.workloadKey == record.Spec.Key() {
			return leg, part
		}
	}
	return nil, nil
}

func (r *RunConnector) deliverWorkspaceProgress(ctx context.Context, record dispatch.Record, progress domain.Progress) {
	leg, part := r.workspaceLegOf(record)
	if leg == nil {
		return
	}
	runtime := progress.Outputs[runseat.WorkspaceProgressRuntime]
	if runtime != "" && !workspaceRuntimeServesPart(runtime, part) {
		log.Printf("action.workspace leg %s: Worker %s announced a runtime for lanes other than its own; not relayed", leg.offer.WorkloadID, part.workerID)
		runtime = ""
	}
	var held *runcontrol.ArtifactDigest
	if encoded := progress.Outputs[runseat.WorkspaceProgressHeld]; encoded != "" {
		var digest runcontrol.ArtifactDigest
		if json.Unmarshal([]byte(encoded), &digest) == nil {
			held = &digest
		}
	}
	var receipts []runseat.Receipt
	if encoded := progress.Outputs[runseat.WorkspaceProgressReceipts]; encoded != "" {
		_ = json.Unmarshal([]byte(encoded), &receipts)
	}
	var storage []contracts.StorageRangeResult
	if encoded := progress.Outputs[runseat.WorkspaceProgressStorage]; encoded != "" {
		_ = json.Unmarshal([]byte(encoded), &storage)
	}
	r.goSafe("workspace_report", func() {
		leg.sending.Lock()
		defer leg.sending.Unlock()
		if !leg.ended {
			r.relayWorkspace(ctx, leg, part, runtime, held, receipts, storage)
		}
	})
}

func workspaceRuntimeServesPart(runtime string, part *runWorkspacePart) bool {
	var announced struct {
		LaneIDs []string `json:"lane_ids"`
	}
	if json.Unmarshal([]byte(runtime), &announced) != nil || len(announced.LaneIDs) != len(part.lanes) {
		return false
	}
	own := make(map[string]bool, len(part.lanes))
	for _, lane := range part.lanes {
		own[lane.LaneID] = true
	}
	for _, laneID := range announced.LaneIDs {
		if !own[laneID] {
			return false
		}
		delete(own, laneID)
	}
	return true
}

func (r *RunConnector) relayWorkspace(ctx context.Context, leg *runWorkspaceLeg, part *runWorkspacePart, runtime string, held *runcontrol.ArtifactDigest,
	receipts []runseat.Receipt, storage []contracts.StorageRangeResult) {
	offer, workerID := leg.offer, part.workerID
	if runtime != "" && !leg.runtimeSent[workerID] && json.Valid([]byte(runtime)) {
		message := contracts.RoomWorkloadRuntimeWire{Type: contracts.RoomWorkloadRuntimeType, SchemaVersion: contracts.RoomWorkloadSchema,
			Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID, Attempt: offer.Attempt,
			WorkerID: workerID, Runtime: json.RawMessage(runtime), ReportedAt: time.Now().UTC()}
		if err := r.report(ctx, contracts.RoomWorkloadRuntimeType, message); err != nil {
			log.Printf("announce action.workspace leg %s: %v", offer.WorkloadID, err)
		} else {
			leg.runtimeSent[workerID] = true
		}
	}
	fresh := receipts[min(leg.relayed[workerID], len(receipts)):]
	sendHeld := held != nil && !leg.heldSent && offer.Details.Direction == runseat.WorkspaceRead
	freshStorage := storage[min(leg.storageRelayed[workerID], len(storage)):]
	if err := checkWorkspaceStorageResults(leg, part, freshStorage); err != nil {

		log.Printf("action.workspace leg %s: Worker %s reported storage results of no lane of its part, not relayed: %v", offer.WorkloadID, workerID, err)
		leg.storageRelayed[workerID] = len(storage)
		freshStorage = nil
	}
	for len(fresh) > 0 || sendHeld || len(freshStorage) > 0 {
		batch := freshStorage[:min(len(freshStorage), workspaceStorageBatch)]
		details := workspaceProgressDetail{Receipts: append([]runseat.Receipt{}, fresh...), StorageResults: batch}
		if sendHeld {
			details.Artifact = held
		}
		for _, receipt := range fresh {
			details.BytesDelta += receipt.SizeBytes
		}
		leg.progressSeq++
		message := workspaceProgress{Type: contracts.RoomWorkloadProgressType, SchemaVersion: contracts.RoomWorkloadSchema,
			Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID, Attempt: offer.Attempt, WorkerIDs: leg.workerIDs,
			ProgressID: fmt.Sprintf("%s/attempt-%d/%d", offer.WorkloadID, offer.Attempt, leg.progressSeq),
			ReportedAt: time.Now().UTC(), Details: details}
		if err := r.report(ctx, contracts.RoomWorkloadProgressType, message); err != nil {
			log.Printf("relay action.workspace progress of %s: %v", offer.WorkloadID, err)
			return
		}
		leg.relayed[workerID] += len(fresh)
		leg.storageRelayed[workerID] += len(batch)
		leg.files += int64(len(fresh))
		leg.bytes += details.BytesDelta
		leg.heldSent = leg.heldSent || sendHeld
		fresh, sendHeld, freshStorage = nil, false, freshStorage[len(batch):]
	}
}

func (r *RunConnector) deliverWorkspaceResult(ctx context.Context, record dispatch.Record, result domain.Result) {
	leg, part := r.workspaceLegOf(record)
	if leg == nil {
		return
	}
	var outcome runseat.WorkspaceOutcome
	failure := (*contracts.RoomWorkloadFailure)(nil)
	if json.Unmarshal([]byte(result.Outputs[runseat.WorkspaceResultOutcome]), &outcome) != nil {

		detail := clip(fallback(result.ErrorMessage, "the leg ended on the Worker without an outcome"), 1024)
		failure = &contracts.RoomWorkloadFailure{Origin: "worker", Code: "workspace_unavailable", Retryable: true, Detail: &detail}
	} else if outcome.Failure != nil {
		detail := clip(outcome.Failure.Detail, 1024)
		failure = &contracts.RoomWorkloadFailure{Origin: "worker", Code: outcome.Failure.Code, Retryable: outcome.Failure.Retryable, Detail: &detail}
	}
	r.mu.Lock()
	part.done = true
	all := true
	for _, other := range leg.parts {
		all = all && other.done
	}
	if all && r.workspaces[leg.offer.WorkloadID] == leg {
		delete(r.workspaces, leg.offer.WorkloadID)
	}
	r.mu.Unlock()
	r.goSafe("workspace_report", func() {
		func() {
			leg.sending.Lock()
			defer leg.sending.Unlock()
			if !leg.ended {

				r.relayWorkspace(ctx, leg, part, "", outcome.Artifact, outcome.Receipts, outcome.StorageResults)
				if failure != nil {
					leg.failures = append(leg.failures, *failure)
				}
			}
		}()
		if all {
			r.closeWorkspace(ctx, leg, nil)
		}
	})
}

func (r *RunConnector) closeWorkspace(ctx context.Context, leg *runWorkspaceLeg, failure *contracts.RoomWorkloadFailure) {
	leg.sending.Lock()
	defer leg.sending.Unlock()
	if leg.ended {
		return
	}
	leg.ended = true
	if failure != nil {
		leg.failures = append(leg.failures, *failure)
	}
	offer := leg.offer
	workerIDs := leg.workerIDs
	if len(workerIDs) == 0 {
		log.Printf("close action.workspace leg %s: no Worker to name", offer.WorkloadID)
		return
	}
	failures := leg.failures
	if failures == nil {
		failures = []contracts.RoomWorkloadFailure{}
	}
	r.mu.Lock()
	artifact := leg.artifact
	r.mu.Unlock()
	if len(failures) > 0 && leg.files == 0 && !leg.heldSent {
		artifact = nil
	}
	message := workspaceResult{Type: contracts.RoomWorkloadResultType, SchemaVersion: contracts.RoomWorkloadSchema,
		Kind: offer.Kind, WorkloadID: offer.WorkloadID, UnitID: offer.UnitID, Attempt: offer.Attempt, WorkerIDs: workerIDs,
		ResultID: fmt.Sprintf("%s/result/attempt-%d", offer.WorkloadID, offer.Attempt), ReportedAt: time.Now().UTC(),
		Details: workspaceResultDetail{Files: leg.files, Bytes: leg.bytes, Artifact: artifact}, Failures: failures}
	deadline := time.Now().Add(time.Minute)
	for {
		err := r.report(ctx, contracts.RoomWorkloadResultType, message)
		if err == nil {
			log.Printf("action.workspace leg %s ended: %d files, %d bytes, %d failures", offer.WorkloadID, leg.files, leg.bytes, len(failures))
			return
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			log.Printf("close action.workspace leg %s: %v", offer.WorkloadID, err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}
