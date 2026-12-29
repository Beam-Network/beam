package runseat

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

const (
	WorkspaceKind = "action.workspace"

	WorkspaceCapability = "run.workspace"

	WorkspaceProtocol = "beam.run.workspace/1"

	WorkspaceRuntimeSchema = "run-workspace-runtime/v1"

	WorkspaceMountPath = "run-workspace"

	WorkspaceLaneMountPath = "run-lanes"

	WorkspaceLaneMaxChunks = 16_384

	WorkspaceStorageMaxChunks = 10_000

	WorkspaceStorageLaneSuffix = ".storage"
	WorkspaceRead              = "read"
	WorkspaceWrite             = "write"
)

const (
	WorkspacePeerWorkers = "workers"
	WorkspacePeerReport  = "report"
	WorkspacePeerAgents  = "agents"
	WorkspacePeerWorker  = "worker"
	WorkspacePeerAgent   = "agent"
	WorkspacePeerStorage = "storage"
)

const StorageSourceSeat = "storage"

const (
	WorkspaceProgressRuntime  = "run_workspace_runtime"
	WorkspaceProgressHeld     = "run_workspace_held"
	WorkspaceProgressReceipts = "run_workspace_receipts"
	WorkspaceProgressStorage  = "run_workspace_storage"
	WorkspaceResultOutcome    = "run_workspace_result"
)

type WorkspaceSeat struct {
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	Path      string `json:"path,omitempty"`
}

type WorkspaceSource struct {
	SeatID               string    `json:"seat_id"`
	WorkerID             string    `json:"worker_id"`
	Transport            string    `json:"transport"`
	BaseURL              string    `json:"base_url"`
	TLSCertificateSHA256 string    `json:"tls_certificate_sha256"`
	AccessToken          string    `json:"access_token"`
	ExpiresAt            time.Time `json:"expires_at"`
}

type WorkspaceStorageLane struct {
	Storage       WorkspaceStorageEnd         `json:"storage"`
	WorkerSeatID  string                      `json:"worker_seat_id"`
	CoordinatorID string                      `json:"coordinator_id"`
	RoomID        string                      `json:"room_id"`
	ChannelID     string                      `json:"channel_id"`
	File          WorkspaceLaneFile           `json:"file"`
	Intent        contracts.TunnelLeaseIntent `json:"intent"`
}

type WorkspaceStorageEnd struct {
	MemberID   string `json:"member_id"`
	ResourceID string `json:"resource_id"`
}

type WorkspaceLaneFile struct {
	SizeBytes      int64 `json:"size_bytes"`
	ChunkSizeBytes int64 `json:"chunk_size_bytes"`
	ChunkCount     int64 `json:"chunk_count"`
}

type WorkspaceLane struct {
	LaneID         string                `json:"lane_id"`
	Attempt        int64                 `json:"attempt"`
	Role           string                `json:"role"`
	AgentSeatID    string                `json:"agent_seat_id"`
	WorkerSeatID   string                `json:"worker_seat_id"`
	TargetMemberID string                `json:"target_member_id,omitempty"`
	ChunkSizeBytes int64                 `json:"chunk_size_bytes"`
	Lease          contracts.TunnelLease `json:"lease"`
}

type Workspace struct {
	RunID      string                    `json:"run_id"`
	TransferID string                    `json:"transfer_id"`
	WorkloadID string                    `json:"workload_id"`
	UnitID     string                    `json:"unit_id"`
	Attempt    uint64                    `json:"attempt"`
	Direction  string                    `json:"direction"`
	Seats      []WorkspaceSeat           `json:"seats"`
	Artifact   runcontrol.ArtifactDigest `json:"artifact"`
	Peer       string                    `json:"peer"`
	Source     *WorkspaceSource          `json:"source,omitempty"`
	Lanes      []WorkspaceLane           `json:"lanes,omitempty"`
	ExpiresAt  time.Time                 `json:"expires_at"`
}

type WorkspaceRuntime struct {
	SchemaVersion        string                    `json:"schema_version"`
	WorkloadID           string                    `json:"workload_id"`
	UnitID               string                    `json:"unit_id"`
	Epoch                uint64                    `json:"epoch"`
	Attempt              uint64                    `json:"attempt"`
	WorkerID             string                    `json:"worker_id"`
	Capability           string                    `json:"capability"`
	Transport            string                    `json:"transport"`
	BaseURL              string                    `json:"base_url"`
	TLSCertificateSHA256 string                    `json:"tls_certificate_sha256"`
	ExpiresAt            time.Time                 `json:"expires_at"`
	AccessToken          string                    `json:"access_token"`
	Artifact             runcontrol.ArtifactDigest `json:"artifact"`
	LaneIDs              []string                  `json:"lane_ids"`
}

type WorkspaceOutcome struct {
	Artifact       *runcontrol.ArtifactDigest     `json:"artifact,omitempty"`
	Receipts       []Receipt                      `json:"receipts,omitempty"`
	Bytes          int64                          `json:"bytes"`
	StorageResults []contracts.StorageRangeResult `json:"storage_results,omitempty"`
	Failure        *WorkspaceFailure              `json:"failure,omitempty"`
}

type WorkspaceFailure struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Detail    string `json:"detail,omitempty"`
}

var (
	workspaceToken     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	workspaceSHA256    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	workspaceInputPath = regexp.MustCompile(`^inputs(/[A-Za-z0-9_][A-Za-z0-9._-]*)+$`)
)

func ValidWorkspaceToken(value string) bool { return workspaceToken.MatchString(value) }

func ValidWorkspacePath(value string) bool {
	return len(value) <= 512 && workspaceInputPath.MatchString(value) && !strings.Contains(value, "/../") && !strings.HasSuffix(value, "/..")
}

func (w Workspace) Validate(now time.Time) error {
	switch {
	case !workspaceToken.MatchString(w.RunID) || !workspaceToken.MatchString(w.TransferID) || w.WorkloadID == "" || w.Attempt == 0:
		return errors.New("a workspace leg names its run, transfer, workload and attempt")
	case w.Direction != WorkspaceRead && w.Direction != WorkspaceWrite:
		return errors.New("a workspace leg reads or writes")
	case len(w.Seats) == 0 || len(w.Seats) > runcontrol.MaxBatch || (w.Direction == WorkspaceRead && len(w.Seats) != 1):
		return errors.New("a read leg reads one seat, a write leg writes 1 to 256")
	case !workspaceSHA256.MatchString(w.Artifact.SHA256) || w.Artifact.SizeBytes <= 0 || w.Artifact.SizeBytes > runcontrol.MaxArtifactBytes:
		return errors.New("a workspace leg names one artifact by its sha256 and size")
	case !now.Before(w.ExpiresAt):
		return errors.New("the workspace leg has expired")
	}
	seen := map[string]bool{}
	for _, seat := range w.Seats {
		if !workspaceToken.MatchString(seat.SeatID) || !workspaceToken.MatchString(seat.AttemptID) || seen[seat.SeatID] ||
			(seat.Path != "" && (w.Direction != WorkspaceWrite || !ValidWorkspacePath(seat.Path))) {
			return errors.New("a leg's seats are unique, a write's paths inputs/…")
		}
		seen[seat.SeatID] = true
	}
	switch w.Peer {
	case WorkspacePeerWorkers, WorkspacePeerReport:
		if w.Direction != WorkspaceRead {
			return errors.New("only a read leg serves Workers or reports")
		}
	case WorkspacePeerWorker:
		source := w.Source
		if w.Direction != WorkspaceWrite || source == nil {
			return errors.New("a write leg from a Worker names its source")
		}
		endpoint, err := url.Parse(source.BaseURL)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" ||
			endpoint.Fragment != "" || !workspaceSHA256.MatchString(source.TLSCertificateSHA256) || source.AccessToken == "" ||
			source.Transport != contracts.RoomWorkerHTTPSTransport || !now.Before(source.ExpiresAt) {
			return errors.New("the source is a Worker's live HTTPS runtime")
		}
	case WorkspacePeerStorage:
		return w.validateStorageLane(now)
	case WorkspacePeerAgents, WorkspacePeerAgent:
		return w.validateLanes(now)
	default:
		return errors.New("the Worker serves the peers workers, report, agents, worker, agent and storage")
	}
	if len(w.Lanes) != 0 {
		return errors.New("only agent and storage peers have lanes")
	}
	return nil
}

func (w Workspace) validateStorageLane(now time.Time) error {
	if len(w.Lanes) != 1 {
		return errors.New("a storage leg has one storage lane")
	}
	lane := w.Lanes[0]
	role, target := contracts.TunnelLeaseRoleSourceRead, ""
	if w.Direction == WorkspaceRead {
		role, target = contracts.TunnelLeaseRoleTargetWrite, lane.TargetMemberID
	}
	seated := false
	for _, seat := range w.Seats {
		seated = seated || seat.SeatID == lane.WorkerSeatID
	}
	storage := lane.Lease.Storage
	switch {
	case lane.LaneID != w.WorkloadID+WorkspaceStorageLaneSuffix || lane.Attempt <= 0 || lane.Role != role || lane.AgentSeatID != "" || !seated ||
		(role == contracts.TunnelLeaseRoleSourceRead && lane.TargetMemberID != ""):
		return errors.New("a storage lane joins one seat of the leg and the storage end, in the leg's direction")
	case lane.ChunkSizeBytes <= 0 || (w.Artifact.SizeBytes+lane.ChunkSizeBytes-1)/lane.ChunkSizeBytes > WorkspaceStorageMaxChunks:
		return errors.New("a storage lane's chunks cover the file in at most 10,000 chunks")
	case storage == nil || lane.Lease.Protocol != contracts.RoomStorageCapability || lane.Lease.Validate(role, target, now) != nil:
		return errors.New("a storage lane carries its live room.transfer.storage.v2 storage lease")
	case storage.SizeBytes != w.Artifact.SizeBytes || (role == contracts.TunnelLeaseRoleTargetWrite && (target == "" || storage.MemberID != target)):
		return errors.New("a storage lease names this file and, for a write to storage, the lane's storage member")
	case strings.TrimSpace(lane.Lease.Endpoints[0].Headers["X-Beam-Path-Token"]) == "":
		return errors.New("a storage lease's route control carries its path token")
	}
	return nil
}

func (w Workspace) validateLanes(now time.Time) error {
	agents := w.Peer == WorkspacePeerAgents
	if agents != (w.Direction == WorkspaceRead) {
		return errors.New("agent lanes are served by a read (agents) or taken by a write (agent)")
	}
	if len(w.Lanes) == 0 || len(w.Lanes) > runcontrol.MaxBatch || (!agents && len(w.Lanes) != len(w.Seats)) {
		return errors.New("a leg serving agents has 1 to 256 lanes, a write from an agent one per seat")
	}
	seats := map[string]bool{}
	for _, seat := range w.Seats {
		seats[seat.SeatID] = true
	}
	ends, tokens := map[string]bool{}, map[string]bool{}
	for _, lane := range w.Lanes {
		role, target, end := contracts.TunnelLeaseRoleSourceRead, "", lane.WorkerSeatID
		if agents {
			role, target, end = contracts.TunnelLeaseRoleTargetWrite, lane.TargetMemberID, lane.AgentSeatID
		}
		token := ""
		for _, endpoint := range lane.Lease.Endpoints {
			if value := strings.TrimSpace(endpoint.Headers["X-Beam-Path-Token"]); value != "" && token == "" {
				token = value
			}
		}
		switch {
		case lane.LaneID == "" || lane.Attempt <= 0 || lane.Role != role || !workspaceToken.MatchString(lane.AgentSeatID) ||
			!seats[lane.WorkerSeatID] || (agents && lane.WorkerSeatID != w.Seats[0].SeatID) || (agents && target == "") || ends[end]:
			return errors.New("a lane joins one agent seat and one seat of the leg, in the leg's direction")
		case lane.ChunkSizeBytes <= 0 || (w.Artifact.SizeBytes+lane.ChunkSizeBytes-1)/lane.ChunkSizeBytes > WorkspaceLaneMaxChunks:
			return errors.New("a lane's chunks cover the file in at most 16,384 chunks")
		case lane.Lease.Protocol != contracts.RoomStorageCapability || lane.Lease.Storage != nil || lane.Lease.Validate(role, target, now) != nil:
			return errors.New("a lane carries its live room.transfer.storage.v2 lease with the agent's receipt key")
		case token == "" || tokens[token]:
			return errors.New("each lane's lease has its own path token")
		case !agents && lane.AgentSeatID != w.Lanes[0].AgentSeatID:
			return errors.New("a write's lanes come from one agent seat")
		}
		ends[end], tokens[token] = true, true
	}
	return nil
}

func WorkspaceReference(runID, workloadID string) string { return runID + "/" + workloadID }
