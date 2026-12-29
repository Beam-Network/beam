package runs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const WorkspaceLegKind domain.Kind = runseat.WorkspaceKind

const workspaceLegMaxSeats = runcontrol.MaxBatch

const workspaceProducedPerSeat = 512

type workspaceLegSeat struct {
	SeatID    string  `json:"seat_id"`
	AttemptID string  `json:"attempt_id"`
	Path      *string `json:"path"`
}

type workspaceLegOutput struct {
	InvocationID *string             `json:"invocation_id"`
	Occurrence   *runcontrol.StepRef `json:"occurrence"`
	Port         string              `json:"port"`
	Part         *runcontrol.Part    `json:"part"`
}

type workspaceLegPeer struct {
	Kind   string                        `json:"kind"`
	Source *runseat.WorkspaceSource      `json:"source,omitempty"`
	Lanes  []json.RawMessage             `json:"lanes,omitempty"`
	Lane   *runseat.WorkspaceStorageLane `json:"lane,omitempty"`
}

type workspaceLegDetails struct {
	RunID      string                     `json:"run_id"`
	TransferID string                     `json:"transfer_id"`
	Hotkey     string                     `json:"hotkey"`
	Direction  string                     `json:"direction"`
	Seats      []workspaceLegSeat         `json:"seats"`
	Artifact   *runcontrol.ArtifactDigest `json:"artifact"`
	Output     *workspaceLegOutput        `json:"output"`
	Peer       workspaceLegPeer           `json:"peer"`
	ExpiresAt  time.Time                  `json:"expires_at"`
}

type workspaceLegOffer = contracts.RoomWorkloadOfferWire[workspaceLegDetails]

type workspaceProvisioningResult struct {
	Type           string      `json:"type"`
	SchemaVersion  string      `json:"schema_version"`
	Kind           domain.Kind `json:"kind"`
	WorkloadID     string      `json:"workload_id"`
	UnitID         string      `json:"unit_id"`
	Epoch          uint64      `json:"epoch"`
	Attempt        uint64      `json:"attempt"`
	ProvisioningID string      `json:"provisioning_id"`
	WorkerIDs      []string    `json:"worker_ids"`
	Admitted       bool        `json:"admitted"`
	Reason         *string     `json:"reason"`
	ReportedAt     time.Time   `json:"reported_at"`
}

type workspaceProgress struct {
	Type          string                  `json:"type"`
	SchemaVersion string                  `json:"schema_version"`
	Kind          domain.Kind             `json:"kind"`
	WorkloadID    string                  `json:"workload_id"`
	UnitID        string                  `json:"unit_id"`
	Epoch         uint64                  `json:"epoch"`
	Attempt       uint64                  `json:"attempt"`
	WorkerIDs     []string                `json:"worker_ids"`
	ProgressID    string                  `json:"progress_id"`
	ReportedAt    time.Time               `json:"reported_at"`
	Details       workspaceProgressDetail `json:"details"`
}

type workspaceProgressDetail struct {
	Artifact   *runcontrol.ArtifactDigest `json:"artifact"`
	Receipts   []runseat.Receipt          `json:"receipts"`
	BytesDelta int64                      `json:"bytes_delta"`

	StorageResults []contracts.StorageRangeResult `json:"storage_results,omitempty"`
}

const workspaceStorageBatch = 1024

type workspaceResult struct {
	Type          string                          `json:"type"`
	SchemaVersion string                          `json:"schema_version"`
	Kind          domain.Kind                     `json:"kind"`
	WorkloadID    string                          `json:"workload_id"`
	UnitID        string                          `json:"unit_id"`
	Epoch         uint64                          `json:"epoch"`
	Attempt       uint64                          `json:"attempt"`
	WorkerIDs     []string                        `json:"worker_ids"`
	ResultID      string                          `json:"result_id"`
	ReportedAt    time.Time                       `json:"reported_at"`
	Details       workspaceResultDetail           `json:"details"`
	Failures      []contracts.RoomWorkloadFailure `json:"failures"`
}

type workspaceResultDetail struct {
	Files    int64                      `json:"files"`
	Bytes    int64                      `json:"bytes"`
	Artifact *runcontrol.ArtifactDigest `json:"artifact"`
}

type runWorkspaceLeg struct {
	offer     workspaceLegOffer
	workerIDs []string
	parts     map[string]*runWorkspacePart

	artifact *runcontrol.ArtifactDigest

	sending sync.Mutex

	runtimeSent map[string]bool
	heldSent    bool
	relayed     map[string]int

	storageRelayed map[string]int
	progressSeq    int64
	files          int64
	bytes          int64
	failures       []contracts.RoomWorkloadFailure
	ended          bool
}

type runWorkspacePart struct {
	workerID, nodeID string
	seats            []runseat.WorkspaceSeat

	lanes            []runseat.WorkspaceLane
	workloadKey      string
	dispatched, done bool
}

type outputResult struct {
	invocationID string
	occurrence   runcontrol.StepRef
	part         runcontrol.Part
	merge        bool
	nodeID       string
}

type workspaceProduced struct {
	result   outputResult
	port     string
	shard    *int64
	artifact runcontrol.ArtifactDigest
}

type workspaceDelivery struct {
	transferID string
	result     outputResult
	port       string
	shard      *int64
}

func workspacePartWorkloadID(workloadID, workerID string) string {
	sum := sha256.Sum256([]byte(workloadID + "\x00" + workerID))
	return "wsp_" + hex.EncodeToString(sum[:16])
}
