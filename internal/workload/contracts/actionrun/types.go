package actionrun

import (
	"encoding/json"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

const SchemaVersion = "action-run/v1"

const (
	MaxPayloadBytes          = 1_048_576
	MaxInlineJSONBytes       = 65_536
	MaxDepth                 = 64
	MaxInlineJSONDepth       = 48
	MaxGroupSize             = 256
	MaxAttempts              = 3
	MaxCancelGraceSeconds    = 300
	MaxCapabilityWorkers     = 1_024
	MaxHeartbeatAttempts     = 1_024
	MaxReconcilePageAttempts = 1_000
	MaxStatusOutputs         = 1_024
	MaxInputs                = 64
	MaxPerRankInputs         = 4
	MaxOutputs               = 64
	MaxSandboxCommandBytes   = 8_192
)

type Failure struct {
	Code   string  `json:"code"`
	Detail *string `json:"detail"`
}

type GPURequest struct {
	Count        int64    `json:"count"`
	Models       []string `json:"models,omitempty"`
	MinVRAMBytes int64    `json:"min_vram_bytes,omitempty"`
}

type ResourceRequest struct {
	CPUMillis    int64       `json:"cpu_millis,omitempty"`
	MemoryBytes  int64       `json:"memory_bytes"`
	ScratchBytes int64       `json:"scratch_bytes"`
	SHMBytes     int64       `json:"shm_bytes,omitempty"`
	GPU          *GPURequest `json:"gpu,omitempty"`
}

type GPUGrant struct {
	Count     int64  `json:"count"`
	Model     string `json:"model"`
	VRAMBytes int64  `json:"vram_bytes"`
}

type ResourceGrant struct {
	CPUMillis    int64     `json:"cpu_millis,omitempty"`
	MemoryBytes  int64     `json:"memory_bytes"`
	ScratchBytes int64     `json:"scratch_bytes"`
	SHMBytes     int64     `json:"shm_bytes,omitempty"`
	GPU          *GPUGrant `json:"gpu,omitempty"`
}

type GPUCapability struct {
	Model         string `json:"model"`
	Count         int64  `json:"count"`
	VRAMBytes     int64  `json:"vram_bytes"`
	DriverVersion string `json:"driver_version,omitempty"`
	CUDAVersion   string `json:"cuda_version,omitempty"`
}

type ExchangeLimits struct {
	MaxFileBytes     int64 `json:"max_file_bytes"`
	TotalBytesBudget int64 `json:"total_bytes_budget"`
	InboxMaxBytes    int64 `json:"inbox_max_bytes"`
}

type Usage struct {
	WallSeconds           float64  `json:"wall_seconds"`
	CPUSeconds            *float64 `json:"cpu_seconds,omitempty"`
	GPUSeconds            *float64 `json:"gpu_seconds,omitempty"`
	ExchangeBytesSent     *int64   `json:"exchange_bytes_sent,omitempty"`
	ExchangeBytesReceived *int64   `json:"exchange_bytes_received,omitempty"`
}

type LaunchInputSource struct {
	Rank   int64  `json:"rank"`
	Source string `json:"source"`
}

type LaunchInput struct {
	Name         string              `json:"name"`
	Path         string              `json:"path"`
	Distribution string              `json:"distribution"`
	Source       string              `json:"source,omitempty"`
	Sources      []LaunchInputSource `json:"sources,omitempty"`
}

type LaunchOutput struct {
	Name        string  `json:"name"`
	Path        string  `json:"path"`
	Required    bool    `json:"required"`
	Destination string  `json:"destination"`
	Ranks       []int64 `json:"ranks,omitempty"`
}

type StorageDestination struct {
	StorageRef string `json:"storage_ref"`
}

type Launch struct {
	Type                  string              `json:"type"`
	SchemaVersion         string              `json:"schema_version"`
	RequestID             string              `json:"request_id"`
	IdempotencyKey        string              `json:"idempotency_key"`
	ActionPackageName     string              `json:"action_package_name"`
	ActionVersion         string              `json:"action_version,omitempty"`
	ActionDistTag         string              `json:"action_dist_tag,omitempty"`
	Shape                 string              `json:"shape"`
	GroupSize             int64               `json:"group_size"`
	Resources             ResourceRequest     `json:"resources"`
	MemberLossPolicy      string              `json:"member_loss_policy,omitempty"`
	Input                 json.RawMessage     `json:"input,omitempty"`
	Config                json.RawMessage     `json:"config,omitempty"`
	Inputs                []LaunchInput       `json:"inputs"`
	Outputs               []LaunchOutput      `json:"outputs"`
	CheckpointDestination *StorageDestination `json:"checkpoint_destination,omitempty"`
	ExchangeLimits        *ExchangeLimits     `json:"exchange_limits,omitempty"`
	DeadlineAt            string              `json:"deadline_at,omitempty"`
	MaxAttempts           int64               `json:"max_attempts,omitempty"`
	MinimumTrustLevel     string              `json:"minimum_trust_level,omitempty"`
}

type CreditReservation struct {
	ReservationID   string  `json:"reservation_id"`
	ReservedCredits float64 `json:"reserved_credits"`
}

type LaunchAck struct {
	Type              string             `json:"type"`
	SchemaVersion     string             `json:"schema_version"`
	RequestID         *string            `json:"request_id"`
	IdempotencyKey    *string            `json:"idempotency_key"`
	Accepted          bool               `json:"accepted"`
	Created           *bool              `json:"created,omitempty"`
	RunID             string             `json:"run_id,omitempty"`
	Status            string             `json:"status,omitempty"`
	ActionPackageName string             `json:"action_package_name,omitempty"`
	ActionVersion     string             `json:"action_version,omitempty"`
	ArtifactSHA256    string             `json:"artifact_sha256,omitempty"`
	TrustLevel        string             `json:"trust_level,omitempty"`
	CreditReservation *CreditReservation `json:"credit_reservation,omitempty"`
	Error             *Failure           `json:"error,omitempty"`
}

type RunCancel struct {
	Type          string  `json:"type"`
	SchemaVersion string  `json:"schema_version"`
	RequestID     string  `json:"request_id"`
	RunID         string  `json:"run_id"`
	Reason        *string `json:"reason"`
}

type RunCancelAck struct {
	Type          string   `json:"type"`
	SchemaVersion string   `json:"schema_version"`
	RequestID     *string  `json:"request_id"`
	RunID         *string  `json:"run_id"`
	Accepted      bool     `json:"accepted"`
	Status        string   `json:"status,omitempty"`
	Error         *Failure `json:"error,omitempty"`
}

type Status struct {
	Type          string `json:"type"`
	SchemaVersion string `json:"schema_version"`
	RequestID     string `json:"request_id"`
	RunID         string `json:"run_id"`
}

type MemberProjection struct {
	Rank           int64   `json:"rank"`
	ExecutionID    string  `json:"execution_id"`
	Attempt        *int64  `json:"attempt"`
	AttemptID      *string `json:"attempt_id"`
	AttemptStatus  *string `json:"attempt_status"`
	Hotkey         *string `json:"hotkey"`
	WorkerID       *string `json:"worker_id"`
	LeaseExpiresAt *string `json:"lease_expires_at"`
}

type LatestCheckpoint struct {
	CheckpointID string `json:"checkpoint_id"`
	Rank         int64  `json:"rank"`
	Step         int64  `json:"step"`
	DurableAt    string `json:"durable_at"`
}

type OutputStatus struct {
	Name       string  `json:"name"`
	Rank       int64   `json:"rank"`
	Status     string  `json:"status"`
	TransferID *string `json:"transfer_id"`
}

type RunProjection struct {
	RunID             string             `json:"run_id"`
	Status            string             `json:"status"`
	Shape             string             `json:"shape"`
	GroupSize         int64              `json:"group_size"`
	MembershipEpoch   int64              `json:"membership_epoch"`
	MemberLossPolicy  string             `json:"member_loss_policy"`
	ActionPackageName string             `json:"action_package_name"`
	ActionVersion     string             `json:"action_version"`
	ArtifactSHA256    string             `json:"artifact_sha256"`
	TrustLevel        string             `json:"trust_level"`
	CreatedAt         string             `json:"created_at"`
	UpdatedAt         string             `json:"updated_at"`
	DeadlineAt        *string            `json:"deadline_at"`
	Failure           *Failure           `json:"failure"`
	Members           []MemberProjection `json:"members"`
	LatestCheckpoint  *LatestCheckpoint  `json:"latest_checkpoint"`
	Outputs           []OutputStatus     `json:"outputs"`
	Usage             *Usage             `json:"usage"`
}

type StatusReply struct {
	Type          string         `json:"type"`
	SchemaVersion string         `json:"schema_version"`
	RequestID     *string        `json:"request_id"`
	Accepted      bool           `json:"accepted"`
	Run           *RunProjection `json:"run,omitempty"`
	RunID         *string        `json:"run_id"`
	Error         *Failure       `json:"error,omitempty"`
}

func (reply StatusReply) MarshalJSON() ([]byte, error) {
	type plain StatusReply
	if !reply.Accepted {
		return json.Marshal(plain(reply))
	}
	return json.Marshal(struct {
		plain
		RunID *string `json:"run_id,omitempty"`
	}{plain: plain(reply)})
}

type PlacedMember struct {
	Rank      int64  `json:"rank"`
	AttemptID string `json:"attempt_id"`
	WorkerID  string `json:"worker_id"`
}

type EventPlaced struct {
	Hotkey  string         `json:"hotkey"`
	Members []PlacedMember `json:"members"`
}

type EventMemberRunning struct {
	Rank      int64  `json:"rank"`
	Attempt   int64  `json:"attempt"`
	AttemptID string `json:"attempt_id"`
}

type EventMembershipChanged struct {
	MembershipEpoch int64   `json:"membership_epoch"`
	Ranks           []int64 `json:"ranks"`
	LostRanks       []int64 `json:"lost_ranks"`
}

type EventProgress struct {
	Rank    int64              `json:"rank"`
	Phase   string             `json:"phase"`
	Step    *int64             `json:"step"`
	Metrics map[string]float64 `json:"metrics"`
}

type EventCheckpointDurable struct {
	CheckpointID string `json:"checkpoint_id"`
	Rank         int64  `json:"rank"`
	Step         int64  `json:"step"`
}

type EventOutputReady struct {
	Name       string `json:"name"`
	Rank       int64  `json:"rank"`
	TransferID string `json:"transfer_id"`
}

type EventTerminal struct {
	Status         string   `json:"status"`
	Failure        *Failure `json:"failure"`
	Usage          Usage    `json:"usage"`
	ChargedCredits float64  `json:"charged_credits"`
}

type RunEvent struct {
	Type          string `json:"type"`
	SchemaVersion string `json:"schema_version"`
	RunID         string `json:"run_id"`
	EventID       string `json:"event_id"`
	Sequence      int64  `json:"sequence"`
	OccurredAt    string `json:"occurred_at"`
	Kind          string `json:"kind"`
	Details       any    `json:"details"`
}

func (event *RunEvent) UnmarshalJSON(data []byte) error {
	type plain RunEvent
	var raw struct {
		plain
		Details json.RawMessage `json:"details"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*event = RunEvent(raw.plain)
	var details any
	switch event.Kind {
	case "placed":
		details = &EventPlaced{}
	case "member_running":
		details = &EventMemberRunning{}
	case "membership_changed":
		details = &EventMembershipChanged{}
	case "progress":
		details = &EventProgress{}
	case "checkpoint_durable":
		details = &EventCheckpointDurable{}
	case "output_ready":
		details = &EventOutputReady{}
	case "terminal":
		details = &EventTerminal{}
	default:
		event.Details = nil
		return nil
	}
	if err := json.Unmarshal(raw.Details, details); err != nil {
		return err
	}
	event.Details = details
	return nil
}

type Header struct {
	Type          string `json:"type"`
	SchemaVersion string `json:"schema_version"`
	MessageID     string `json:"message_id"`
}

type AckHeader struct {
	Type           string   `json:"type"`
	SchemaVersion  string   `json:"schema_version"`
	AckedMessageID *string  `json:"acked_message_id"`
	Accepted       bool     `json:"accepted"`
	Error          *Failure `json:"error"`
}

const (
	WorkerFeatureExecute    = "action.execute"
	WorkerFeatureRunSeat    = "run.seat"
	WorkerFeatureRunServe   = "run.serve"
	WorkerFeatureRunStreams = "run.streams"

	WorkerFeatureRunServeHead = FeatureRunServeHead

	WorkerFeatureRunServeGrant = FeatureRunServeGrant

	WorkerFeatureRunModelsGrant = FeatureRunModelsGrant
)

var WorkerFeatures = []string{WorkerFeatureExecute, WorkerFeatureRunSeat, WorkerFeatureRunServe, WorkerFeatureRunStreams,
	WorkerFeatureRunServeHead, WorkerFeatureRunServeGrant, WorkerFeatureRunModelsGrant}

const FeatureRunRelay = "run.relay"

const FeatureRunServeHead = "run.serve.head"

const FeatureRunServeGrant = "run.serve.grant"

const FeatureRunModelsGrant = "run.models.grant"

const FeatureRunCircuitReverse = "run.circuit.reverse"

const FeatureRunCircuitRelay = "run.circuit.relay"

const FeatureRunCircuitCross = "run.circuit.cross"

const FeatureRunSeatSpread = "run.seat.spread"

const FeatureRunSeatReserved = "run.seat.reserved"

type WorkerCapability struct {
	WorkerID     string         `json:"worker_id"`
	Features     []string       `json:"features"`
	Runtimes     []string       `json:"runtimes"`
	CPUMillis    int64          `json:"cpu_millis,omitempty"`
	MemoryBytes  int64          `json:"memory_bytes,omitempty"`
	ScratchBytes int64          `json:"scratch_bytes,omitempty"`
	GPU          *GPUCapability `json:"gpu,omitempty"`

	LaneSeats bool `json:"lane_seats,omitempty"`

	Site   string `json:"site,omitempty"`
	Region string `json:"region,omitempty"`

	Reachability string `json:"reachability,omitempty"`
}

const (
	ReachabilityDirect    = "direct"
	ReachabilityPunchable = "punchable"
	ReachabilityRelayOnly = "relay_only"
)

var ReachabilityClasses = []string{ReachabilityDirect, ReachabilityPunchable, ReachabilityRelayOnly}

type ActionCapability struct {
	Header
	Sequence             int64              `json:"sequence"`
	ReportedAt           string             `json:"reported_at"`
	Runtimes             []string           `json:"runtimes"`
	Features             []string           `json:"features"`
	AcceptedTrustLevels  []string           `json:"accepted_trust_levels"`
	MaxConcurrentActions int64              `json:"max_concurrent_actions"`
	Workers              []WorkerCapability `json:"workers"`

	Capacity *CapacitySummary `json:"capacity,omitempty"`
}

const FeatureRunSeatShared = "run.seat.shared"

const (
	MaxCapacityRooms = 32

	MaxCapacityGPURooms   = 32
	MaxCapacityGPUModels  = 16
	MinCapacityCeiling    = 0.5
	MaxCapacityCeiling    = 1.0
	MaxCapacityCPUCeiling = 2.0
	MinCapacityHealth     = 0.25
)

const MaxCapacityReservedRooms = 8

var (
	CapacityByteBuckets = []int64{1 << 29, 1 << 30, 2 << 30, 4 << 30, 8 << 30, 16 << 30, 32 << 30, 64 << 30, 128 << 30, 256 << 30, 512 << 30}
	CapacityCPUBuckets  = []int64{1_000, 2_000, 4_000, 8_000, 16_000, 32_000, 64_000, 128_000}
	CapacityGPUBuckets  = []int64{1, 2, 4, 8, 16, 32, 64}
)

type CapacitySummary struct {
	Workers CapacityWorkers `json:"workers"`

	Features  []string          `json:"features"`
	Runtimes  []string          `json:"runtimes"`
	Ceiling   CapacityCeiling   `json:"ceiling"`
	Totals    CapacityTotals    `json:"totals"`
	Histogram CapacityHistogram `json:"histogram"`

	Rooms []CapacityRoom `json:"rooms"`

	GPURooms []CapacityRoom `json:"gpu_rooms,omitempty"`

	ReservedRooms []CapacityRoom  `json:"reserved_rooms,omitempty"`
	Health        *CapacityHealth `json:"health,omitempty"`

	Reachability *CapacityReachability `json:"reachability,omitempty"`
}

type CapacityReachability struct {
	Direct    int64 `json:"direct"`
	Punchable int64 `json:"punchable"`
	RelayOnly int64 `json:"relay_only"`
}

func (r CapacityReachability) Count(class string) int64 {
	switch class {
	case ReachabilityDirect:
		return r.Direct
	case ReachabilityPunchable:
		return r.Punchable
	case ReachabilityRelayOnly:
		return r.RelayOnly
	}
	return 0
}

type CapacityWorkers struct {
	Available int64 `json:"available"`
	Idle      int64 `json:"idle"`
}

type CapacityCeiling struct {
	Memory  float64 `json:"memory"`
	VRAM    float64 `json:"vram"`
	Scratch float64 `json:"scratch"`
	CPU     float64 `json:"cpu"`
}

type CapacityTotal struct {
	Declared int64 `json:"declared"`
	Budget   int64 `json:"budget"`
	Free     int64 `json:"free"`
}

type CapacityTotals struct {
	CPUMillis    CapacityTotal `json:"cpu_millis"`
	MemoryBytes  CapacityTotal `json:"memory_bytes"`
	ScratchBytes CapacityTotal `json:"scratch_bytes"`
	VRAMBytes    CapacityTotal `json:"vram_bytes"`
	GPUs         CapacityTotal `json:"gpus"`
}

type CapacityHistogram struct {
	MemoryBytes     []int64                `json:"memory_bytes"`
	VRAMBytes       []int64                `json:"vram_bytes"`
	CPUMillis       []int64                `json:"cpu_millis"`
	MemoryBytesIdle []int64                `json:"memory_bytes_idle"`
	VRAMBytesIdle   []int64                `json:"vram_bytes_idle"`
	CPUMillisIdle   []int64                `json:"cpu_millis_idle"`
	GPUs            []CapacityGPUHistogram `json:"gpus"`
}

type CapacityGPUHistogram struct {
	Model     string  `json:"model"`
	VRAMBytes int64   `json:"vram_bytes"`
	Workers   []int64 `json:"workers"`
}

type CapacityRoom struct {
	WorkerID     string         `json:"worker_id"`
	Features     []string       `json:"features"`
	Runtimes     []string       `json:"runtimes"`
	CPUMillis    int64          `json:"cpu_millis"`
	MemoryBytes  int64          `json:"memory_bytes"`
	ScratchBytes int64          `json:"scratch_bytes"`
	GPU          *GPUCapability `json:"gpu,omitempty"`
	Idle         bool           `json:"idle,omitempty"`
	Site         string         `json:"site,omitempty"`
	Region       string         `json:"region,omitempty"`

	Reachability string `json:"reachability,omitempty"`

	Reservation string `json:"reservation,omitempty"`
}

type CapacityHealth struct {
	Min  float64 `json:"min"`
	Mean float64 `json:"mean"`
}

type ActionCapabilityAck struct {
	AckHeader
	Sequence *int64 `json:"sequence"`
}

type OfferExecution struct {
	Rank        int64  `json:"rank"`
	ExecutionID string `json:"execution_id"`
	AttemptID   string `json:"attempt_id"`
	Attempt     int64  `json:"attempt"`
}

type ActionOffer struct {
	Header
	RunID             string           `json:"run_id"`
	OfferID           string           `json:"offer_id"`
	Shape             string           `json:"shape"`
	GroupSize         int64            `json:"group_size"`
	Placement         string           `json:"placement"`
	Runtime           string           `json:"runtime"`
	TrustLevel        string           `json:"trust_level"`
	ActionPackageName string           `json:"action_package_name"`
	ActionVersion     string           `json:"action_version"`
	ArtifactSHA256    string           `json:"artifact_sha256"`
	Resources         ResourceRequest  `json:"resources"`
	OfferExpiresAt    string           `json:"offer_expires_at"`
	Executions        []OfferExecution `json:"executions"`
}

type ProvisionedMember struct {
	Rank        int64  `json:"rank"`
	ExecutionID string `json:"execution_id"`
	AttemptID   string `json:"attempt_id"`
	WorkerID    string `json:"worker_id"`
}

type ActionProvisioned struct {
	Header
	RunID         string              `json:"run_id"`
	OfferID       string              `json:"offer_id"`
	ProvisionedAt string              `json:"provisioned_at"`
	Members       []ProvisionedMember `json:"members"`
}

type ActionProvisionedAck struct {
	AckHeader
	RunID   *string `json:"run_id"`
	OfferID *string `json:"offer_id"`
}

type ActionOfferRejected struct {
	Header
	RunID      string   `json:"run_id"`
	OfferID    string   `json:"offer_id"`
	AttemptIDs []string `json:"attempt_ids"`
	Reason     string   `json:"reason"`
	Detail     *string  `json:"detail"`
}

type ActionOfferRejectedAck struct {
	AckHeader
	RunID   *string `json:"run_id"`
	OfferID *string `json:"offer_id"`
}

type InputDeclaration struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	Distribution string `json:"distribution"`
	TransferID   string `json:"transfer_id,omitempty"`
	SizeBytes    *int64 `json:"size_bytes,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

type OutputDeclaration struct {
	Name     string  `json:"name"`
	Path     string  `json:"path"`
	Required bool    `json:"required"`
	MaxBytes int64   `json:"max_bytes,omitempty"`
	Ranks    []int64 `json:"ranks,omitempty"`
}

type ExchangeBinding struct {
	SessionID string         `json:"session_id"`
	Limits    ExchangeLimits `json:"limits"`
	ExpiresAt string         `json:"expires_at"`
}

type CheckpointDestination struct {
	MaxCheckpointBytes int64 `json:"max_checkpoint_bytes"`
}

type ResumeFrom struct {
	CheckpointID string `json:"checkpoint_id"`
	Step         int64  `json:"step"`
	Path         string `json:"path"`
	TransferID   string `json:"transfer_id"`
}

type RetryPolicy struct {
	Retry       string `json:"retry"`
	Resume      string `json:"resume"`
	MaxAttempts int64  `json:"max_attempts"`
}

type StartShared struct {
	ActionPackageName     string                           `json:"action_package_name"`
	ActionVersion         string                           `json:"action_version"`
	Entrypoint            string                           `json:"entrypoint,omitempty"`
	ArtifactSHA256        string                           `json:"artifact_sha256"`
	TimeoutSeconds        int64                            `json:"timeout_seconds"`
	Input                 json.RawMessage                  `json:"input,omitempty"`
	Config                json.RawMessage                  `json:"config,omitempty"`
	RegistryArtifact      contracts.ActionRegistryArtifact `json:"registry_artifact"`
	Sandbox               contracts.ActionSandbox          `json:"sandbox"`
	HostRPCMethods        []string                         `json:"host_rpc_methods,omitempty"`
	Shape                 string                           `json:"shape"`
	GroupSize             int64                            `json:"group_size"`
	Attempt               int64                            `json:"attempt"`
	Placement             string                           `json:"placement"`
	TrustLevel            string                           `json:"trust_level"`
	Resources             ResourceGrant                    `json:"resources"`
	Inputs                []InputDeclaration               `json:"inputs"`
	Outputs               []OutputDeclaration              `json:"outputs"`
	Exchange              *ExchangeBinding                 `json:"exchange,omitempty"`
	CheckpointDestination *CheckpointDestination           `json:"checkpoint_destination,omitempty"`
	ResumeFrom            *ResumeFrom                      `json:"resume_from,omitempty"`
	MemberLossPolicy      string                           `json:"member_loss_policy"`
	RetryPolicy           RetryPolicy                      `json:"retry_policy"`
}

type RankInput struct {
	Name       string `json:"name"`
	TransferID string `json:"transfer_id"`
	SizeBytes  *int64 `json:"size_bytes,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

type StartExecution struct {
	Rank           int64       `json:"rank"`
	ExecutionID    string      `json:"execution_id"`
	TaskID         string      `json:"task_id"`
	LeaseExpiresAt string      `json:"lease_expires_at"`
	Inputs         []RankInput `json:"inputs"`
}

type ActionStart struct {
	Header
	RunID      string           `json:"run_id"`
	OfferID    string           `json:"offer_id"`
	Shared     StartShared      `json:"shared"`
	Executions []StartExecution `json:"executions"`
}

type ExecutionInput struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	TransferID   string `json:"transfer_id"`
	Distribution string `json:"distribution"`
	SizeBytes    *int64 `json:"size_bytes,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

type ExecutionSpec struct {
	StartShared
	TaskID         string              `json:"task_id"`
	RunID          string              `json:"run_id"`
	ExecutionID    string              `json:"execution_id"`
	Rank           int64               `json:"rank"`
	LeaseExpiresAt string              `json:"lease_expires_at"`
	Inputs         []ExecutionInput    `json:"inputs"`
	Outputs        []OutputDeclaration `json:"outputs"`
}

func ExpandStart(start *ActionStart) []ExecutionSpec {
	specs := make([]ExecutionSpec, 0, len(start.Executions))
	for _, entry := range start.Executions {
		spec := ExecutionSpec{
			StartShared:    start.Shared,
			TaskID:         entry.TaskID,
			RunID:          start.RunID,
			ExecutionID:    entry.ExecutionID,
			Rank:           entry.Rank,
			LeaseExpiresAt: entry.LeaseExpiresAt,
			Inputs:         []ExecutionInput{},
			Outputs:        []OutputDeclaration{},
		}
		for _, input := range start.Shared.Inputs {
			own := ExecutionInput{Name: input.Name, Path: input.Path, Distribution: input.Distribution,
				TransferID: input.TransferID, SizeBytes: input.SizeBytes, SHA256: input.SHA256}
			if input.Distribution == "per_rank" {
				own.TransferID, own.SizeBytes, own.SHA256 = "", nil, ""
				for _, candidate := range entry.Inputs {
					if candidate.Name == input.Name {
						own.TransferID, own.SizeBytes, own.SHA256 = candidate.TransferID, candidate.SizeBytes, candidate.SHA256
						break
					}
				}
			}
			spec.Inputs = append(spec.Inputs, own)
		}
		for _, output := range start.Shared.Outputs {
			if len(output.Ranks) == 0 || containsRank(output.Ranks, entry.Rank) {
				spec.Outputs = append(spec.Outputs, output)
			}
		}
		specs = append(specs, spec)
	}
	return specs
}

func containsRank(ranks []int64, rank int64) bool {
	for _, candidate := range ranks {
		if candidate == rank {
			return true
		}
	}
	return false
}

type StartAckAttempt struct {
	AttemptID  string  `json:"attempt_id"`
	Dispatched bool    `json:"dispatched"`
	Reason     string  `json:"reason,omitempty"`
	Detail     *string `json:"detail"`
}

func (attempt StartAckAttempt) MarshalJSON() ([]byte, error) {
	type plain StartAckAttempt
	if !attempt.Dispatched {
		return json.Marshal(plain(attempt))
	}
	return json.Marshal(struct {
		plain
		Detail *string `json:"detail,omitempty"`
	}{plain: plain(attempt)})
}

type ActionStartAck struct {
	AckHeader
	RunID    *string           `json:"run_id"`
	Attempts []StartAckAttempt `json:"attempts"`
}

type HeartbeatAttempt struct {
	RunID        string `json:"run_id"`
	AttemptID    string `json:"attempt_id"`
	WorkerID     string `json:"worker_id"`
	Status       string `json:"status"`
	WorkerSeenAt string `json:"worker_seen_at,omitempty"`
}

type ActionHeartbeat struct {
	Header
	SentAt   string             `json:"sent_at"`
	Attempts []HeartbeatAttempt `json:"attempts"`
}

type Lease struct {
	AttemptID      string `json:"attempt_id"`
	Renewed        bool   `json:"renewed"`
	LeaseExpiresAt string `json:"lease_expires_at,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type ActionHeartbeatAck struct {
	AckHeader
	Leases []Lease `json:"leases"`
}

type CheckpointRequest struct {
	CheckpointID string `json:"checkpoint_id"`
	Step         int64  `json:"step"`
	Path         string `json:"path"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA256       string `json:"sha256"`
}

type ActionProgress struct {
	Header
	RunID             string             `json:"run_id"`
	AttemptID         string             `json:"attempt_id"`
	Rank              int64              `json:"rank"`
	Sequence          int64              `json:"sequence"`
	ReportedAt        string             `json:"reported_at"`
	Status            string             `json:"status"`
	Phase             string             `json:"phase"`
	Step              *int64             `json:"step"`
	Metrics           map[string]float64 `json:"metrics"`
	CheckpointRequest *CheckpointRequest `json:"checkpoint_request"`
}

type CheckpointGrant struct {
	CheckpointID string `json:"checkpoint_id"`
	Accepted     bool   `json:"accepted"`
	TransferID   string `json:"transfer_id,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

type ActionProgressAck struct {
	AckHeader
	RunID      *string          `json:"run_id"`
	AttemptID  *string          `json:"attempt_id"`
	Sequence   *int64           `json:"sequence"`
	Checkpoint *CheckpointGrant `json:"checkpoint"`
}

type MembershipMember struct {
	Rank      int64  `json:"rank"`
	AttemptID string `json:"attempt_id"`
	WorkerID  string `json:"worker_id"`
}

type LostMember struct {
	Rank      int64  `json:"rank"`
	AttemptID string `json:"attempt_id"`
	Reason    string `json:"reason"`
}

type ActionMembership struct {
	Header
	RunID             string             `json:"run_id"`
	ExchangeSessionID string             `json:"exchange_session_id"`
	MembershipEpoch   int64              `json:"membership_epoch"`
	IssuedAt          string             `json:"issued_at"`
	Members           []MembershipMember `json:"members"`
	Lost              []LostMember       `json:"lost"`
}

type ActionMembershipAck struct {
	AckHeader
	RunID               *string  `json:"run_id"`
	MembershipEpoch     *int64   `json:"membership_epoch"`
	DeliveredAttemptIDs []string `json:"delivered_attempt_ids"`
}

type ResultFailure struct {
	Code      string  `json:"code"`
	Detail    *string `json:"detail"`
	Retryable bool    `json:"retryable"`
}

type ResultOutput struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type ActionResult struct {
	Header
	RunID       string         `json:"run_id"`
	ExecutionID string         `json:"execution_id"`
	AttemptID   string         `json:"attempt_id"`
	Rank        int64          `json:"rank"`
	WorkerID    string         `json:"worker_id"`
	Status      string         `json:"status"`
	FinishedAt  string         `json:"finished_at"`
	ExitCode    *int64         `json:"exit_code"`
	Failure     *ResultFailure `json:"failure"`
	Outputs     []ResultOutput `json:"outputs"`
	LogTail     *string        `json:"log_tail"`
	Usage       Usage          `json:"usage"`
}

type Workspace struct {
	Action      string `json:"action"`
	RetainUntil string `json:"retain_until,omitempty"`
}

type ActionResultAck struct {
	AckHeader
	RunID     *string    `json:"run_id"`
	AttemptID *string    `json:"attempt_id"`
	Workspace *Workspace `json:"workspace"`
}

type ActionCancel struct {
	Header
	RunID        string   `json:"run_id"`
	AttemptIDs   []string `json:"attempt_ids"`
	Reason       string   `json:"reason"`
	GraceSeconds int64    `json:"grace_seconds"`
}

type CancelOutcome struct {
	AttemptID string `json:"attempt_id"`
	Outcome   string `json:"outcome"`
}

type ActionCancelAck struct {
	AckHeader
	RunID    *string         `json:"run_id"`
	Attempts []CancelOutcome `json:"attempts"`
}

type ActionReconcile struct {
	Header
	RequestedAt string `json:"requested_at"`
	Reason      string `json:"reason"`
}

type ReconcileAttempt struct {
	RunID     string  `json:"run_id"`
	AttemptID string  `json:"attempt_id"`
	Rank      int64   `json:"rank"`
	WorkerID  *string `json:"worker_id"`
	Status    string  `json:"status"`
}

type ActionReconcileReport struct {
	Header
	ReconcileMessageID string             `json:"reconcile_message_id"`
	ReportedAt         string             `json:"reported_at"`
	Page               int64              `json:"page"`
	LastPage           bool               `json:"last_page"`
	Attempts           []ReconcileAttempt `json:"attempts"`
}

type ActionReconcileReportAck struct {
	AckHeader
	Page *int64 `json:"page"`
}

type ActionCheckpoint struct {
	Header
	RunID        string  `json:"run_id"`
	AttemptID    string  `json:"attempt_id"`
	CheckpointID string  `json:"checkpoint_id"`
	Step         int64   `json:"step"`
	Outcome      string  `json:"outcome"`
	DurableAt    string  `json:"durable_at,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	Detail       *string `json:"detail"`
}

func (checkpoint ActionCheckpoint) MarshalJSON() ([]byte, error) {
	type plain ActionCheckpoint
	if checkpoint.Outcome != "durable" {
		return json.Marshal(plain(checkpoint))
	}
	return json.Marshal(struct {
		plain
		Detail *string `json:"detail,omitempty"`
	}{plain: plain(checkpoint)})
}

type ActionCheckpointAck struct {
	AckHeader
	RunID        *string `json:"run_id"`
	AttemptID    *string `json:"attempt_id"`
	CheckpointID *string `json:"checkpoint_id"`
}
