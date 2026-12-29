package workspace

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomtransfer"
)

func (h *WorkspaceHandler) lanes(ctx context.Context, p *workspacePart) *runseat.WorkspaceFailure {
	leg := p.leg
	expiresAt := leg.ExpiresAt
	latest := time.Time{}
	for _, lane := range leg.Lanes {
		if lane.Lease.ExpiresAt.After(latest) {
			latest = lane.Lease.ExpiresAt
		}
	}
	if latest.Before(expiresAt) {
		expiresAt = latest
	}
	if limit := h.now().Add(workspaceMaxRuntime); expiresAt.After(limit) {
		expiresAt = limit
	}
	ctx, cancel := context.WithDeadline(ctx, expiresAt)
	defer cancel()
	token, err := workspaceToken()
	if err != nil {
		return legFailure("artifact_unavailable", true, "%v", err)
	}
	session := roomtransfer.NewFileLanes(token, h.now, func(bytes int64) { p.moved.Add(bytes) })
	serving := leg.Peer == runseat.WorkspacePeerAgents
	sinks := map[string]*receiving{}
	defer func() {
		for _, sink := range sinks {
			sink.discard()
		}
	}()
	fileLane := func(lane runseat.WorkspaceLane) roomtransfer.FileLane {
		return roomtransfer.FileLane{TransferID: leg.TransferID, LaneID: lane.LaneID, Role: lane.Role, TargetMemberID: lane.TargetMemberID,
			Lease: lane.Lease, FileSizeBytes: leg.Artifact.SizeBytes, ChunkSizeBytes: lane.ChunkSizeBytes}
	}
	if serving {
		source, failure := p.hold(ctx)
		if failure != nil {
			return failure
		}
		digests := map[int64][]string{}
		for _, lane := range leg.Lanes {
			if digests[lane.ChunkSizeBytes] == nil {
				computed, err := roomtransfer.ChunkDigests(ctx, source, leg.Artifact.SizeBytes, lane.ChunkSizeBytes)
				if err != nil {
					return legFailure("artifact_unavailable", true, "hash the artifact's chunks: %v", err)
				}
				digests[lane.ChunkSizeBytes] = computed
			}
			if err := session.ServeFile(fileLane(lane), source, digests[lane.ChunkSizeBytes]); err != nil {
				return legFailure("peer_unavailable", true, "lane %s: %v", lane.LaneID, err)
			}
		}
	} else {
		for _, lane := range leg.Lanes {
			seat, ok := legSeat(leg, lane.WorkerSeatID)
			if !ok {
				return legFailure("artifact_unavailable", false, "lane %s names no seat of this part", lane.LaneID)
			}
			sink, failure := p.receivingInto([]runseat.WorkspaceSeat{seat}, true)
			if failure != nil {
				return failure
			}
			sinks[lane.LaneID] = sink

			if err := session.ReceiveInto(fileLane(lane), sink.file); err != nil {
				return legFailure("peer_unavailable", true, "lane %s: %v", lane.LaneID, err)
			}
		}
	}
	baseURL, fingerprint, unmount, err := h.server.Mount(runseat.WorkspaceLaneMountPath, leg.WorkloadID, expiresAt, session.ServeHTTP)
	if err != nil {
		return legFailure("peer_unavailable", true, "serve the lanes: %v", err)
	}
	defer unmount()
	started := time.Now()
	laneIDs := make([]string, 0, len(leg.Lanes))
	for _, lane := range leg.Lanes {
		laneIDs = append(laneIDs, lane.LaneID)
	}
	runtime, _ := json.Marshal(runseat.WorkspaceRuntime{SchemaVersion: runseat.WorkspaceRuntimeSchema,
		WorkloadID: leg.WorkloadID, UnitID: leg.UnitID, Attempt: leg.Attempt, WorkerID: p.workerID,
		Capability: runseat.WorkspaceKind, Transport: contracts.RoomWorkerHTTPSTransport,
		BaseURL: WorkspaceLaneURL(baseURL, leg.WorkloadID), TLSCertificateSHA256: fingerprint, ExpiresAt: expiresAt.UTC(),
		AccessToken: token, Artifact: leg.Artifact, LaneIDs: laneIDs})
	p.mu.Lock()
	p.runtime = string(runtime)
	p.mu.Unlock()

	lanes := map[string]runseat.WorkspaceLane{}
	for _, lane := range leg.Lanes {
		lanes[lane.LaneID] = lane
	}
	recorded := map[string]bool{}
	var failure *runseat.WorkspaceFailure
	for {
		for _, state := range session.States() {
			if !state.Ended || recorded[state.LaneID] {
				continue
			}
			recorded[state.LaneID] = true
			lane := lanes[state.LaneID]
			switch {
			case state.Failure != nil:
				failure = laneFailure(lane, *state.Failure)
			case serving:
				final := *state.Final
				p.mu.Lock()
				p.receipts = append(p.receipts, runseat.Receipt{FromSeat: lane.WorkerSeatID, ToSeat: lane.AgentSeatID,
					SHA256: leg.Artifact.SHA256, SizeBytes: leg.Artifact.SizeBytes, DurationMS: time.Since(started).Milliseconds(), AgentReceipt: &final})
				p.mu.Unlock()
			default:
				sink := sinks[state.LaneID]
				delete(sinks, state.LaneID)
				if kept := sink.keep(lane.AgentSeatID, started); kept != nil {
					failure = kept
					session.Fail(state.LaneID, contracts.RoomFailure{Origin: "worker", Code: kept.Code, Retryable: kept.Retryable, Detail: kept.Detail})
				}
			}
		}
		if len(recorded) == len(leg.Lanes) && (failure != nil || !serving) {
			return failure
		}
		select {
		case <-ctx.Done():
			if len(recorded) == len(leg.Lanes) {
				return nil
			}
			return legFailure("peer_unavailable", true, "%d of %d lanes ended before the leg did", len(recorded), len(leg.Lanes))
		case <-session.Changed():
		}
	}
}

func laneFailure(lane runseat.WorkspaceLane, failure contracts.RoomFailure) *runseat.WorkspaceFailure {
	if failure.Origin == "worker" {
		return &runseat.WorkspaceFailure{Code: failure.Code, Retryable: failure.Retryable, Detail: failure.Detail}
	}
	return legFailure("peer_unavailable", failure.Retryable, "lane %s: agent seat %s: %s %s", lane.LaneID, lane.AgentSeatID, failure.Origin, failure.Code)
}

func legSeat(leg runseat.Workspace, seatID string) (runseat.WorkspaceSeat, bool) {
	for _, seat := range leg.Seats {
		if seat.SeatID == seatID {
			return seat, true
		}
	}
	return runseat.WorkspaceSeat{}, false
}

func WorkspaceLaneURL(baseURL, workloadID string) string {
	return strings.TrimRight(baseURL, "/") + "/v1/" + runseat.WorkspaceLaneMountPath + "/" + url.PathEscape(workloadID)
}
