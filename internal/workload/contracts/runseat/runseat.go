package runseat

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

const (
	Capability = "run.seat"

	ServeCapability = "run.serve"

	ServeHeadCapability = "run.serve.head"

	ServeGrantCapability = "run.serve.grant"

	ModelsGrantCapability = "run.models.grant"

	SourceSystem = "beam-run-engine"

	ExchangeProtocol = "beam.run.exchange/1"

	ExchangeCapability = "action.exchange"

	PolicyRefused = "[policy_refused]"
)

const (
	ProgressStatus  = "run_seat_status"
	ProgressRunning = "run_seat_running"
	ProgressInbox   = "run_seat_inbox"
	ProgressEvents  = "run_seat_events"

	ProgressCalls = "run_seat_calls"

	ProgressLive = "run_seat_progress"

	ResultEvents = "run_seat_events"
)

type LiveProgress struct {
	Seq          int64                      `json:"seq"`
	InvocationID string                     `json:"invocation_id"`
	Steps        *runcontrol.ProgressCount  `json:"steps,omitempty"`
	Epochs       *runcontrol.ProgressCount  `json:"epochs,omitempty"`
	Metrics      map[string]float64         `json:"metrics,omitempty"`
	Sample       *runcontrol.ProgressSample `json:"sample,omitempty"`
}

const (
	MaxWindowBytes     = 512 << 10
	MaxReceiptsByEvent = 256
)

var SlotHostRPCMethods = []string{"logger.debug", "logger.info", "logger.warn", "logger.error", "state.get", "state.set", "state.patch"}

type SlotAction struct {
	Slot             string                           `json:"slot"`
	Package          string                           `json:"package"`
	Version          string                           `json:"version"`
	ArtifactSHA256   string                           `json:"artifact_sha256"`
	Entrypoint       string                           `json:"entrypoint"`
	TimeoutSeconds   int64                            `json:"timeout_seconds,omitempty"`
	RegistryArtifact contracts.ActionRegistryArtifact `json:"registry_artifact"`

	PublisherSignature string                    `json:"publisher_signature,omitempty"`
	Sandbox            contracts.ActionSandbox   `json:"sandbox"`
	Consumes           []runcontrol.ConsumedPort `json:"consumes"`
	Produces           []runcontrol.ProducedPort `json:"produces"`
	Config             json.RawMessage           `json:"config"`

	ImagePull bool `json:"image_pull,omitempty"`

	Models map[string]runcontrol.BoundModel `json:"models,omitempty"`
}

func NewSlotAction(slot runcontrol.SeatSlot) SlotAction {
	descriptor := slot.Descriptor
	return SlotAction{Slot: slot.Slot, Package: slot.Package, Version: slot.Version, ArtifactSHA256: slot.ArtifactSHA256,
		Entrypoint: descriptor.Entrypoint, TimeoutSeconds: descriptor.TimeoutSeconds,
		RegistryArtifact: descriptor.RegistryArtifact, PublisherSignature: descriptor.PublisherSignature,
		Sandbox: descriptor.Sandbox, Consumes: slot.Consumes,
		Produces: slot.Produces, Config: slot.Config, Models: slot.Models}
}

type Peer struct {
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	WorkerID  string `json:"worker_id"`
	NodeID    string `json:"node_id"`
}

type Seat struct {
	RunID       string                  `json:"run_id"`
	SeatID      string                  `json:"seat_id"`
	AttemptID   string                  `json:"attempt_id"`
	Role        string                  `json:"role"`
	Lifetime    string                  `json:"lifetime"`
	Hotkey      string                  `json:"hotkey"`
	TrustLevel  string                  `json:"trust_level"`
	PlanHash    string                  `json:"plan_hash"`
	Epoch       int64                   `json:"epoch"`
	Permissions []string                `json:"permissions"`
	Slots       []SlotAction            `json:"slots"`
	Session     *runcontrol.SeatSession `json:"session,omitempty"`
	Install     []runcontrol.Install    `json:"install"`
	MemoryBytes int64                   `json:"memory_bytes"`
	SHMBytes    int64                   `json:"shm_bytes,omitempty"`

	ExchangeCircuitID string `json:"exchange_circuit_id"`

	Peers []Peer `json:"peers"`

	Serve *Serve `json:"serve,omitempty"`

	Streams *Streams `json:"streams,omitempty"`

	ModelHubOrigins []string `json:"model_hub_origins,omitempty"`
}

const (
	MessageTaskInvoke = "task_invoke"
	MessageTaskCancel = "task_cancel"

	MessageTaskStop      = "task_stop"
	MessageSessionSignal = "session_signal"
	MessageSeatStop      = "seat_stop"

	MessageSeatStreams = "seat_streams"

	MessageHoldArtifact = "hold_artifact"

	MessageCloneExport = "clone_export"

	MessageCloneImport = "clone_import"

	MessageAuditExport = "audit_export"

	MessageSeatResize = "seat_resize"

	MessageModelsGrant = "models_grant"
)

type ModelsGrantRequest struct {
	PublicKey string `json:"public_key"`
}

type ModelsGrantAnswer struct {
	PublicKey string              `json:"public_key"`
	Sealed    string              `json:"sealed,omitempty"`
	ExpiresAt string              `json:"expires_at,omitempty"`
	Refusal   *runcontrol.Failure `json:"refusal,omitempty"`
}

type SeatResize struct {
	CPUMillis        int64 `json:"cpu_millis"`
	MemoryBytes      int64 `json:"memory_bytes"`
	MemoryLimitBytes int64 `json:"memory_limit_bytes"`
	CPULimitMillis   int64 `json:"cpu_limit_millis"`
}

type Message struct {
	Type          string                    `json:"type"`
	TaskInvoke    *runcontrol.TaskInvoke    `json:"task_invoke,omitempty"`
	TaskCancel    *runcontrol.TaskCancel    `json:"task_cancel,omitempty"`
	TaskStop      *runcontrol.TaskStop      `json:"task_stop,omitempty"`
	SessionSignal *runcontrol.SessionSignal `json:"session_signal,omitempty"`
	SeatStop      *runcontrol.SeatStop      `json:"seat_stop,omitempty"`
	SeatStreams   *runcontrol.SeatStreams   `json:"seat_streams,omitempty"`
	CloneExport   *runcontrol.CloneExport   `json:"clone_export,omitempty"`
	CloneImport   *runcontrol.CloneImport   `json:"clone_import,omitempty"`
	AuditExport   *runcontrol.AuditExport   `json:"audit_export,omitempty"`
	SeatResize    *SeatResize               `json:"seat_resize,omitempty"`
	ModelsGrant   *ModelsGrantAnswer        `json:"models_grant,omitempty"`

	LanePeers    map[string]LanePeer `json:"lane_peers,omitempty"`
	Circuit      string              `json:"circuit,omitempty"`
	HoldArtifact *HoldArtifact       `json:"hold_artifact,omitempty"`
	Peers        []Peer              `json:"peers,omitempty"`
}

type Signal struct {
	RunID      string   `json:"run_id"`
	SeatID     string   `json:"seat_id"`
	AttemptID  string   `json:"attempt_id"`
	Sequence   int64    `json:"sequence"`
	AckThrough int64    `json:"ack_through"`
	Message    *Message `json:"message,omitempty"`
}

const (
	EventReady      = "ready"
	EventTaskResult = "task_result"
	EventFrame      = "frame"
	EventLeft       = "left"
	EventReceipts   = "receipts"

	EventRuntime = "runtime"

	EventStreamReceipts = "stream_receipts"

	EventCloneExported = "clone_exported"

	EventCloneImported = "clone_imported"

	EventStreamExported = "stream_exported"

	EventContributionDropped = "contribution_dropped"

	EventModelsGrant = "models_grant"
)

type Event struct {
	Seq        int64       `json:"seq"`
	Kind       string      `json:"kind"`
	At         string      `json:"at"`
	Ready      *Ready      `json:"ready,omitempty"`
	TaskResult *TaskResult `json:"task_result,omitempty"`
	Frame      *FrameEvent `json:"frame,omitempty"`
	Left       *Left       `json:"left,omitempty"`
	Receipts   []Receipt   `json:"receipts,omitempty"`

	Runtime *runcontrol.SeatEndpoint `json:"runtime,omitempty"`

	StreamReceipts *StreamReceiptsEvent `json:"stream_receipts,omitempty"`

	CloneExported *runcontrol.CloneExported `json:"clone_exported,omitempty"`
	CloneImported *runcontrol.CloneImported `json:"clone_imported,omitempty"`

	StreamExported *runcontrol.StreamExported `json:"stream_exported,omitempty"`

	ContributionDropped *runcontrol.ContributionDropped `json:"contribution_dropped,omitempty"`

	ModelsGrant *ModelsGrantRequest `json:"models_grant,omitempty"`
}

type Receipt struct {
	FromSeat   string `json:"from_seat"`
	ToSeat     string `json:"to_seat"`
	SHA256     string `json:"sha256"`
	SizeBytes  int64  `json:"size_bytes"`
	DurationMS int64  `json:"duration_ms"`

	AgentReceipt *contracts.FinalTargetReceipt `json:"agent_receipt,omitempty"`
}

type Ready struct {
	Protocol  *string          `json:"protocol"`
	Installed map[string]int64 `json:"installed"`
}

type TaskResult struct {
	runcontrol.StepRef
	InvocationID string                    `json:"invocation_id"`
	Outputs      []runcontrol.PortArtifact `json:"outputs"`
	Metrics      map[string]float64        `json:"metrics"`
	Units        int64                     `json:"units"`
	WallSeconds  float64                   `json:"wall_seconds"`
	Failure      *runcontrol.TaskFailure   `json:"failure,omitempty"`
}

type OutputArtifact struct {
	Port     string                    `json:"port,omitempty"`
	Shard    *int64                    `json:"shard,omitempty"`
	Path     string                    `json:"path"`
	Artifact runcontrol.ArtifactDigest `json:"artifact"`
}

type FrameEvent struct {
	Frame json.RawMessage `json:"frame"`

	Duty string  `json:"duty,omitempty"`
	Slot *string `json:"slot,omitempty"`

	Part      *runcontrol.Part `json:"part,omitempty"`
	Artifacts []OutputArtifact `json:"artifacts,omitempty"`

	NodeID string `json:"node_id,omitempty"`

	ClosedSequence int64  `json:"closed_sequence,omitempty"`
	Version        *int64 `json:"version,omitempty"`

	GrantIDs []string `json:"grant_ids,omitempty"`

	Round int64 `json:"round"`
}

type Left struct {
	Reason  string              `json:"reason"`
	Failure *runcontrol.Failure `json:"failure"`
}

func ArtifactPath(sha256 string) string { return "artifacts/" + sha256 }

func SeatDirectory(scratchRoot, attemptID string) string {
	return filepath.Join(scratchRoot, "run-seats", attemptID)
}

func WorkspaceDirectory(scratchRoot, attemptID string) string {
	return filepath.Join(SeatDirectory(scratchRoot, attemptID), "workspace")
}

func InboxDirectory(scratchRoot, attemptID string) string {
	return filepath.Join(SeatDirectory(scratchRoot, attemptID), "inbox")
}

func InboxMessageName(sequence int64) string { return fmt.Sprintf("%020d.json", sequence) }

const InboxAckName = "ack"

func SeatReference(runID, seatID string) string { return runID + "/" + seatID }

const (
	ExchangeGet = "get"
	ExchangePut = "put"
)

type ExchangeHeader struct {
	OK        bool   `json:"ok"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Error     string `json:"error,omitempty"`
}
