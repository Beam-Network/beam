package runs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const laneRedeemTimeout = 10 * time.Second

type RunLaneRedeemer interface {
	RedeemLane(context.Context, roomtransfer.RedeemRequest) (contracts.TunnelLease, error)
}

func (r *RunConnector) AttachLaneRedeemer(redeemer RunLaneRedeemer) {
	r.mu.Lock()
	r.laneRedeemer = redeemer
	r.mu.Unlock()
}

type workspaceAgentLane struct {
	Agent struct {
		SeatID   string  `json:"seat_id"`
		AgentID  string  `json:"agent_id"`
		MemberID *string `json:"member_id"`
	} `json:"agent"`
	WorkerSeatID  string `json:"worker_seat_id"`
	CoordinatorID string `json:"coordinator_id"`
	RoomID        string `json:"room_id"`
	ChannelID     string `json:"channel_id"`
	File          struct {
		SizeBytes      int64 `json:"size_bytes"`
		ChunkSizeBytes int64 `json:"chunk_size_bytes"`
		ChunkCount     int64 `json:"chunk_count"`
	} `json:"file"`
	Intent contracts.TunnelLeaseIntent `json:"intent"`
}

func checkWorkspaceLanes(offer workspaceLegOffer, now time.Time) ([]workspaceAgentLane, error) {
	details := offer.Details
	agents := details.Peer.Kind == runseat.WorkspacePeerAgents
	if len(details.Peer.Lanes) == 0 || len(details.Peer.Lanes) > workspaceLegMaxSeats {
		return nil, fmt.Errorf("an agent leg has 1 to %d lanes", workspaceLegMaxSeats)
	}
	artifact := details.Artifact
	if artifact == nil {
		return nil, errors.New("an agent leg names its artifact")
	}
	seats := map[string]bool{}
	for _, seat := range details.Seats {
		seats[seat.SeatID] = true
	}
	lanes := make([]workspaceAgentLane, 0, len(details.Peer.Lanes))
	ends, ids := map[string]bool{}, map[string]bool{}
	for index, raw := range details.Peer.Lanes {
		var lane workspaceAgentLane
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&lane); err != nil {
			return nil, fmt.Errorf("lane %d: %v", index, err)
		}
		intent, file := lane.Intent, lane.File
		deadline, deadlineErr := intent.Deadline()
		role, end := contracts.TunnelLeaseRoleSourceRead, lane.WorkerSeatID
		target := ""
		if agents {
			role, end = contracts.TunnelLeaseRoleTargetWrite, lane.Agent.SeatID
			target = lane.Agent.AgentID
			if lane.Agent.MemberID != nil {
				target = *lane.Agent.MemberID
			}
		}
		switch {
		case !runseat.ValidWorkspaceToken(lane.Agent.SeatID) || lane.Agent.AgentID == "" || (lane.Agent.MemberID != nil && *lane.Agent.MemberID == "") ||
			lane.CoordinatorID == "" || lane.RoomID != offer.RoomID || lane.ChannelID == "":
			return nil, fmt.Errorf("lane %d names no agent seat, coordinator, room or object channel", index)
		case file.SizeBytes != artifact.SizeBytes || file.ChunkSizeBytes <= 0 || file.ChunkCount != (file.SizeBytes+file.ChunkSizeBytes-1)/file.ChunkSizeBytes ||
			file.ChunkCount > runseat.WorkspaceLaneMaxChunks:
			return nil, fmt.Errorf("lane %d does not lay out the artifact", index)
		case intent.IntentID == "" || intent.LaneID == "" || intent.Signature == "" || intent.OrchestratorID == "" || ids[intent.LaneID] ||
			intent.TransferID != details.TransferID || intent.Attempt != int64(offer.Attempt) || intent.Role != role || intent.TargetMemberID != target ||
			intent.ChunkStart != 0 || intent.ChunkEnd != file.ChunkCount-1 || intent.RequiredWorkerCapability != contracts.RoomStorageCapability ||
			deadlineErr != nil || !now.Before(deadline):
			return nil, fmt.Errorf("lane %d's intent is not this leg's whole-file %s intent", index, role)
		case !seats[lane.WorkerSeatID] || (agents && lane.WorkerSeatID != details.Seats[0].SeatID) || ends[end]:
			return nil, fmt.Errorf("lane %d: a read serves one lane per agent seat from its seat, a write takes one lane into each seat", index)
		case !agents && len(lanes) > 0 && lane.Agent.SeatID != lanes[0].Agent.SeatID:
			return nil, fmt.Errorf("lane %d: a write's lanes come from one agent seat", index)
		}
		ends[end], ids[intent.LaneID] = true, true
		lanes = append(lanes, lane)
	}
	if !agents && len(lanes) != len(details.Seats) {
		return nil, errors.New("a write from an agent has one lane per seat")
	}
	return lanes, nil
}

func (r *RunConnector) redeemWorkspaceLanes(ctx context.Context, leg *runWorkspaceLeg, lanes []workspaceAgentLane) error {
	r.mu.Lock()
	redeemer := r.laneRedeemer
	r.mu.Unlock()
	if redeemer == nil {
		return errors.New("this orchestrator has no coordinator lease redeemer for agent lanes")
	}
	partOf := map[string]*runWorkspacePart{}
	for _, part := range leg.parts {
		for _, seat := range part.seats {
			partOf[seat.SeatID] = part
		}
	}
	ctx, cancel := context.WithTimeout(ctx, laneRedeemTimeout)
	defer cancel()
	type redeemed struct {
		lane runseat.WorkspaceLane
		part *runWorkspacePart
		err  error
	}
	results := make([]redeemed, len(lanes))
	var group sync.WaitGroup
	for index, lane := range lanes {
		part := partOf[lane.WorkerSeatID]
		group.Add(1)
		r.goSafe("workspace_lanes", func() {
			defer group.Done()
			lease, err := redeemer.RedeemLane(ctx, roomtransfer.RedeemRequest{SchemaVersion: contracts.RoomStorageSchemaVersion,
				Type: "room_tunnel_lease_redeem", BatchID: lane.Intent.TransferID, RoomID: lane.RoomID, TransferID: lane.Intent.TransferID,
				LaneID: lane.Intent.LaneID, WorkerID: part.workerID, NodeID: part.nodeID, Intent: lane.Intent})
			placed := runseat.WorkspaceLane{LaneID: lane.Intent.LaneID, Attempt: lane.Intent.Attempt, Role: lane.Intent.Role,
				AgentSeatID: lane.Agent.SeatID, WorkerSeatID: lane.WorkerSeatID, TargetMemberID: lane.Intent.TargetMemberID,
				ChunkSizeBytes: lane.File.ChunkSizeBytes, Lease: lease}
			results[index] = redeemed{lane: placed, part: part, err: err}
		})
	}
	group.Wait()
	for _, result := range results {
		if result.err != nil {
			return fmt.Errorf("lane %s: the coordinator did not redeem its intent for Worker %s: %v", result.lane.LaneID, result.part.workerID, result.err)
		}
	}
	r.mu.Lock()
	for _, result := range results {
		result.part.lanes = append(result.part.lanes, result.lane)
	}
	r.mu.Unlock()
	return nil
}

func checkWorkspaceStorageLane(offer workspaceLegOffer, now time.Time) error {
	details := offer.Details
	lane, artifact := details.Peer.Lane, details.Artifact
	if lane == nil || artifact == nil {
		return errors.New("a storage leg names its lane and artifact")
	}
	intent, file := lane.Intent, lane.File
	deadline, deadlineErr := intent.Deadline()
	read := details.Direction == runseat.WorkspaceRead
	role, target := contracts.TunnelLeaseRoleSourceRead, ""
	if read {
		role, target = contracts.TunnelLeaseRoleTargetWrite, lane.Storage.MemberID
	}
	seated := false
	for _, seat := range details.Seats {
		seated = seated || seat.SeatID == lane.WorkerSeatID
	}
	switch {
	case lane.Storage.MemberID == "" || lane.Storage.ResourceID == "" || lane.CoordinatorID == "" || lane.RoomID != offer.RoomID || lane.ChannelID == "":
		return errors.New("the lane names no storage member, resource, coordinator, room or object channel")
	case file.SizeBytes != artifact.SizeBytes || file.ChunkSizeBytes <= 0 || file.ChunkCount != (file.SizeBytes+file.ChunkSizeBytes-1)/file.ChunkSizeBytes ||
		file.ChunkCount > runseat.WorkspaceStorageMaxChunks:
		return errors.New("the lane does not lay out the artifact in at most 10,000 chunks")
	case intent.IntentID == "" || intent.Signature == "" || intent.OrchestratorID == "" || intent.LaneID != offer.WorkloadID+runseat.WorkspaceStorageLaneSuffix ||
		intent.TransferID != details.TransferID || intent.Attempt != int64(offer.Attempt) || intent.Role != role || intent.TargetMemberID != target ||
		intent.ChunkStart != 0 || intent.ChunkEnd != file.ChunkCount-1 || intent.RequiredWorkerCapability != contracts.RoomStorageCapability ||
		deadlineErr != nil || !now.Before(deadline):
		return fmt.Errorf("the lane's intent is not this leg's whole-file %s intent", role)
	case !seated || (read && lane.WorkerSeatID != details.Seats[0].SeatID):
		return errors.New("the lane's Worker seat is not a seat of the leg")
	}
	return nil
}

func (r *RunConnector) redeemWorkspaceStorageLane(ctx context.Context, leg *runWorkspaceLeg, lane runseat.WorkspaceStorageLane) error {
	r.mu.Lock()
	redeemer := r.laneRedeemer
	r.mu.Unlock()
	if redeemer == nil {
		return errors.New("this orchestrator has no coordinator lease redeemer for storage lanes")
	}
	var part *runWorkspacePart
	for _, candidate := range leg.parts {
		for _, seat := range candidate.seats {
			if seat.SeatID == lane.WorkerSeatID {
				part = candidate
			}
		}
	}
	if part == nil {
		return errors.New("the storage lane's seat is not running here")
	}
	if len(leg.parts) != 1 {
		return fmt.Errorf("a storage lane reaches the seats of one Worker; this leg's seats are on %d Workers", len(leg.parts))
	}
	ctx, cancel := context.WithTimeout(ctx, laneRedeemTimeout)
	defer cancel()
	intent := lane.Intent
	lease, err := redeemer.RedeemLane(ctx, roomtransfer.RedeemRequest{SchemaVersion: contracts.RoomStorageSchemaVersion,
		Type: "room_tunnel_lease_redeem", BatchID: intent.TransferID, RoomID: lane.RoomID, TransferID: intent.TransferID,
		LaneID: intent.LaneID, WorkerID: part.workerID, NodeID: part.nodeID, Intent: intent})
	if err != nil {
		return fmt.Errorf("lane %s: the coordinator did not redeem its intent for Worker %s: %v", intent.LaneID, part.workerID, err)
	}
	storage := lease.Storage
	if storage == nil || storage.MemberID != lane.Storage.MemberID || storage.ResourceID != lane.Storage.ResourceID || storage.SizeBytes != lane.File.SizeBytes {
		return fmt.Errorf("lane %s: the coordinator answered no storage lease of the lane's storage end", intent.LaneID)
	}
	r.mu.Lock()
	part.lanes = []runseat.WorkspaceLane{{LaneID: intent.LaneID, Attempt: intent.Attempt, Role: intent.Role, WorkerSeatID: lane.WorkerSeatID,
		TargetMemberID: intent.TargetMemberID, ChunkSizeBytes: lane.File.ChunkSizeBytes, Lease: lease}}
	r.mu.Unlock()
	return nil
}

func checkWorkspaceStorageResults(leg *runWorkspaceLeg, part *runWorkspacePart, results []contracts.StorageRangeResult) error {
	if len(results) == 0 {
		return nil
	}
	artifact := leg.offer.Details.Artifact
	if leg.offer.Details.Peer.Kind != runseat.WorkspacePeerStorage || artifact == nil || len(part.lanes) != 1 || part.lanes[0].Lease.Storage == nil {
		return errors.New("not a storage leg's part")
	}
	lane := part.lanes[0]
	count := (artifact.SizeBytes + lane.ChunkSizeBytes - 1) / lane.ChunkSizeBytes
	now := time.Now()
	for _, result := range results {
		offset, length := contracts.ChunkRange(artifact.SizeBytes, lane.ChunkSizeBytes, result.ChunkIndex)
		digest, digestErr := hex.DecodeString(result.RangeSHA256)
		switch {
		case result.LeaseID != lane.Lease.LeaseID || result.Role != lane.Role || result.MemberID != lane.Lease.Storage.MemberID ||
			result.ChunkIndex < 0 || result.ChunkIndex >= count || result.Offset != offset || result.Length != length ||
			digestErr != nil || len(digest) != sha256.Size || result.CompletedAt.IsZero() || result.CompletedAt.After(now.Add(time.Minute)):
			return fmt.Errorf("chunk %d's result does not match the lane's assignment", result.ChunkIndex)
		case lane.Role == contracts.TunnelLeaseRoleTargetWrite &&
			(result.ETag == "" || result.UploadID == "" || result.PartNumber != contracts.MultipartPartNumber(result.ChunkIndex)):
			return fmt.Errorf("chunk %d's result lacks its multipart part", result.ChunkIndex)
		}
	}
	return nil
}
