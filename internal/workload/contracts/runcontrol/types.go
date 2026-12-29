package runcontrol

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

const (
	DistributedRunSchemaVersion = "distributed-run/v1"
	RunLogSchemaVersion         = "run-log/v1"
	MemberHostSchemaVersion     = "member-host/v1"
	MemberRunProtocol           = "member-run/v3"
	RunOrchSchemaVersion        = "run-orch/v1"
)

const (
	MaxPayloadBytes          = 1_048_576
	MaxEntryBytes            = 65_536
	MaxFrameBytes            = 65_536
	MaxDepth                 = 64
	MaxBatch                 = 256
	MaxAppendRecords         = 64
	MaxEntryItems            = 64
	MaxHeartbeatSeats        = 1_024
	MaxSeatsPerGroup         = 256
	MaxSlotsPerRole          = 4
	MaxInvocationInputRefs   = 512
	MaxInvocationRecipients  = 256
	MaxInlineContributions   = 64
	MaxStagedArtifacts       = 64
	MaxPortDeliveries        = 16
	MaxBatchedReports        = 32
	MaxAttempts              = 3
	MaxCancelGraceSeconds    = 300
	MaxArtifactBytes         = 1 << 40
	MaxRoomRecipients        = 32
	LeaseSeconds             = 60
	HeartbeatIntervalSeconds = 15
	OfferTimeoutSeconds      = 15
	CancelGraceSeconds       = 30
	LogHeartbeatSeconds      = 300

	ProgressMinIntervalSeconds = 5
	MaxProgressTransfers       = 8
	MaxProgressMetrics         = 8
	MaxProgressSampleChars     = 512
)

const (
	PlanHashDomain     = "beam.distributed-run-plan/v1"
	LogSignatureDomain = "beam.run-log/v1"
	LogRecordDomain    = "beam.run-log-record/v1"
)

const OrchestratorSubjectPrefix = "beam.orch.run.v1"

type (
	Failure         = actionrun.Failure
	ResourceRequest = actionrun.ResourceRequest
)

type Location struct {
	Kind          string  `json:"kind"`
	PublicationID *string `json:"publication_id,omitempty"`
	ChannelID     string  `json:"channel_id,omitempty"`
	Hotkey        string  `json:"hotkey,omitempty"`
	AttemptID     string  `json:"attempt_id,omitempty"`
	Path          string  `json:"path,omitempty"`
	SeatID        string  `json:"seat_id,omitempty"`
	StorageRef    string  `json:"storage_ref,omitempty"`
}

const (
	LocationRoomObject    = "room-object"
	LocationSeatWorkspace = "seat-workspace"
	LocationAgentHeld     = "agent-held"
	LocationStorage       = "storage"
)

func (location Location) MarshalJSON() ([]byte, error) {
	switch location.Kind {
	case "room-object":
		return json.Marshal(struct {
			Kind          string  `json:"kind"`
			PublicationID *string `json:"publication_id"`
			ChannelID     string  `json:"channel_id"`
		}{location.Kind, location.PublicationID, location.ChannelID})
	case "seat-workspace":
		return json.Marshal(struct {
			Kind      string `json:"kind"`
			Hotkey    string `json:"hotkey"`
			AttemptID string `json:"attempt_id"`
			Path      string `json:"path"`
		}{location.Kind, location.Hotkey, location.AttemptID, location.Path})
	case LocationAgentHeld:
		return json.Marshal(struct {
			Kind   string `json:"kind"`
			SeatID string `json:"seat_id"`
		}{location.Kind, location.SeatID})
	case "storage":
		return json.Marshal(struct {
			Kind       string `json:"kind"`
			StorageRef string `json:"storage_ref"`
		}{location.Kind, location.StorageRef})
	}
	type plain Location
	return json.Marshal(plain(location))
}

type ArtifactRef struct {
	SHA256    string   `json:"sha256"`
	SizeBytes int64    `json:"size_bytes"`
	MediaType string   `json:"media_type"`
	Location  Location `json:"location"`
}

type ArtifactDigest struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	MediaType string `json:"media_type"`
}

type Endpoint struct {
	Kind          string   `json:"kind"`
	SeatID        string   `json:"seat_id,omitempty"`
	Backend       string   `json:"backend,omitempty"`
	Hotkey        string   `json:"hotkey,omitempty"`
	StorageRef    string   `json:"storage_ref,omitempty"`
	ChannelID     string   `json:"channel_id,omitempty"`
	Recipients    []string `json:"recipients,omitempty"`
	RetainSeconds int64    `json:"retain_seconds,omitempty"`
}

const (
	TransportRoomObject = "room-object"
	TransportExchange   = "exchange"
	TransportTR         = "tr-transfer"
)

func TransportFor(from, to Endpoint) string {
	agentSide := func(end Endpoint) bool {
		return (end.Kind == "seat" && end.Backend != "external-workers") || end.Kind == "room-members"
	}
	if agentSide(from) && agentSide(to) {
		return TransportRoomObject
	}
	if from.Kind == "seat" && to.Kind == "seat" && from.Backend == "external-workers" && to.Backend == "external-workers" &&
		from.Hotkey != "" && from.Hotkey == to.Hotkey {
		return TransportExchange
	}
	return TransportTR
}

type TransferRequest struct {
	TransferRequestID string      `json:"transfer_request_id"`
	RunID             string      `json:"run_id"`
	Artifact          ArtifactRef `json:"artifact"`
	From              Endpoint    `json:"from"`
	To                []Endpoint  `json:"to"`
	Transport         string      `json:"transport"`
	DeadlineAt        string      `json:"deadline_at"`
}

type DeliverySource struct {
	From         Endpoint `json:"from"`
	InvocationID string   `json:"invocation_id,omitempty"`
	Occurrence   *StepRef `json:"occurrence,omitempty"`
	Port         string   `json:"port"`
	Part         *Part    `json:"part,omitempty"`
}

type DeliveryRequest struct {
	TransferRequestID string         `json:"transfer_request_id"`
	RunID             string         `json:"run_id"`
	Source            DeliverySource `json:"source"`
	To                []Endpoint     `json:"to"`
	Transport         string         `json:"transport"`
	DeadlineAt        string         `json:"deadline_at"`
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

type OfferSlot struct {
	Slot           string `json:"slot"`
	Package        string `json:"package"`
	Version        string `json:"version"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

type OfferSeat struct {
	SeatID      string `json:"seat_id"`
	ExecutionID string `json:"execution_id"`
	AttemptID   string `json:"attempt_id"`
	Attempt     int64  `json:"attempt"`
	Rank        int64  `json:"rank"`

	ServeTicket *ServeTicket `json:"serve_ticket,omitempty"`

	Shard *OfferShard `json:"shard,omitempty"`

	Head bool `json:"head,omitempty"`

	Resources *ResourceRequest `json:"resources,omitempty"`
}

type OfferShard struct {
	Shard int64    `json:"shard"`
	Range [2]int64 `json:"range"`
	Bytes int64    `json:"bytes"`

	KVBytes int64 `json:"kv_bytes,omitempty"`
}

type SeatLocality struct {
	Site   string `json:"site,omitempty"`
	Region string `json:"region,omitempty"`
}

type OfferLocality struct {
	Same string `json:"same"`
}

type SeatOffer struct {
	Header
	RunID          string          `json:"run_id"`
	OfferID        string          `json:"offer_id"`
	GroupID        string          `json:"group_id"`
	Role           string          `json:"role"`
	Lifetime       string          `json:"lifetime"`
	Runtime        string          `json:"runtime"`
	TrustLevel     string          `json:"trust_level"`
	Resources      ResourceRequest `json:"resources"`
	Slots          []OfferSlot     `json:"slots"`
	OfferExpiresAt string          `json:"offer_expires_at"`
	Seats          []OfferSeat     `json:"seats"`

	Serve *SeatOfferServe `json:"serve,omitempty"`

	Streams *SeatOfferStreams `json:"streams,omitempty"`

	Locality *OfferLocality `json:"locality,omitempty"`

	SpreadKey string `json:"spread_key,omitempty"`

	Reservation string `json:"reservation,omitempty"`

	HubAccess string `json:"hub_access,omitempty"`
}

type ProvisionedSeat struct {
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	WorkerID  string `json:"worker_id"`

	Circuit *SeatCircuit `json:"circuit,omitempty"`

	LaneKey string `json:"lane_key,omitempty"`

	Locality *SeatLocality `json:"locality,omitempty"`

	Reachability string `json:"reachability,omitempty"`
}

type SeatCircuit struct {
	NodeID        string `json:"node_id"`
	NodePublicKey string `json:"node_public_key"`

	Endpoint string `json:"endpoint,omitempty"`
}

type SeatProvisioned struct {
	Header
	RunID         string            `json:"run_id"`
	OfferID       string            `json:"offer_id"`
	ProvisionedAt string            `json:"provisioned_at"`
	Seats         []ProvisionedSeat `json:"seats"`
}

type SeatOfferRejected struct {
	Header
	RunID   string  `json:"run_id"`
	OfferID string  `json:"offer_id"`
	Reason  string  `json:"reason"`
	Detail  *string `json:"detail"`
}

type RunKeyRegister struct {
	Header
	KeyID     string `json:"key_id"`
	PublicKey string `json:"public_key"`
	NotAfter  string `json:"not_after"`
}

type AppendItem struct {
	BodyBase64 string `json:"body_base64"`
	BodyHash   string `json:"body_hash"`
	Signature  string `json:"signature"`
}

type LogRelay struct {
	Header
	RunID   string       `json:"run_id"`
	Entries []AppendItem `json:"entries"`
}

type SeatProvisionedAck struct {
	AckHeader
	OfferID *string `json:"offer_id"`
}

type SeatOfferRejectedAck struct {
	AckHeader
	OfferID *string `json:"offer_id"`
}

type RunKeyRegisterAck struct {
	AckHeader
	KeyID *string `json:"key_id"`
}

type RelayResult struct {
	BodyHash  string
	Appended  bool
	Sequence  int64
	Duplicate bool
	Code      string
	Detail    *string
}

func (result RelayResult) MarshalJSON() ([]byte, error) {
	if result.Appended {
		return json.Marshal(struct {
			BodyHash  string `json:"body_hash"`
			Appended  bool   `json:"appended"`
			Sequence  int64  `json:"sequence"`
			Duplicate bool   `json:"duplicate"`
		}{result.BodyHash, true, result.Sequence, result.Duplicate})
	}
	return json.Marshal(struct {
		BodyHash string  `json:"body_hash"`
		Appended bool    `json:"appended"`
		Code     string  `json:"code"`
		Detail   *string `json:"detail"`
	}{result.BodyHash, false, result.Code, result.Detail})
}

func (result *RelayResult) UnmarshalJSON(data []byte) error {
	var raw struct {
		BodyHash  string  `json:"body_hash"`
		Appended  bool    `json:"appended"`
		Sequence  int64   `json:"sequence"`
		Duplicate bool    `json:"duplicate"`
		Code      string  `json:"code"`
		Detail    *string `json:"detail"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*result = RelayResult{BodyHash: raw.BodyHash, Appended: raw.Appended, Sequence: raw.Sequence,
		Duplicate: raw.Duplicate, Code: raw.Code, Detail: raw.Detail}
	return nil
}

type LogRelayAck struct {
	AckHeader
	Results []RelayResult `json:"results"`
}

type HostHeader struct {
	Type          string `json:"type"`
	SchemaVersion string `json:"schema_version"`
	MessageID     string `json:"message_id"`
	RunID         string `json:"run_id"`
}

type SeatHolder struct {
	Kind      string `json:"kind"`
	MemberID  string `json:"member_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	Hotkey    string `json:"hotkey,omitempty"`
	AttemptID string `json:"attempt_id,omitempty"`
	KeyPrefix string `json:"key_prefix,omitempty"`
}

type ConsumedPort struct {
	Port        string `json:"port"`
	Cardinality string `json:"cardinality"`
	ActionPort  string `json:"action_port"`
	Kind        string `json:"kind"`
	Format      string `json:"format"`
}

type ProducedPort struct {
	Port       string `json:"port"`
	Optional   bool   `json:"optional"`
	ActionPort string `json:"action_port"`
	Kind       string `json:"kind"`
	Format     string `json:"format"`
}

const SandboxBeamAction = "beam-action"

const SandboxMemberProvided = "member-provided"

const MemberImplProtocol = "member-impl/v1"

type SeatRunDescriptor struct {
	Entrypoint       string                           `json:"entrypoint,omitempty"`
	Sandbox          contracts.ActionSandbox          `json:"sandbox"`
	TimeoutSeconds   int64                            `json:"timeout_seconds"`
	RegistryArtifact contracts.ActionRegistryArtifact `json:"registry_artifact"`
	ManifestSHA256   string                           `json:"manifest_sha256"`

	PublisherSignature string `json:"publisher_signature,omitempty"`

	MemberProvided *MemberProvidedSandbox `json:"-"`
}

type MemberProvidedSandbox struct {
	Runtime      string                   `json:"runtime"`
	Protocol     string                   `json:"protocol"`
	InterfaceID  string                   `json:"interface_id"`
	Default      *contracts.ActionSandbox `json:"default"`
	AllowDefault bool                     `json:"allow_default"`
	Validator    *MemberValidator         `json:"validator"`
}

type MemberValidator struct {
	Package        string            `json:"package"`
	Version        string            `json:"version"`
	ArtifactSHA256 string            `json:"artifact_sha256"`
	Inputs         []string          `json:"inputs"`
	Descriptor     SeatRunDescriptor `json:"descriptor"`
}

func (descriptor *SeatRunDescriptor) UnmarshalJSON(data []byte) error {
	type plain SeatRunDescriptor
	var probe struct {
		Sandbox struct {
			Runtime string `json:"runtime"`
		} `json:"sandbox"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	if probe.Sandbox.Runtime != SandboxMemberProvided {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		return decoder.Decode((*plain)(descriptor))
	}
	var provided memberProvidedDescriptor
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&provided); err != nil {
		return err
	}
	*descriptor = SeatRunDescriptor{Entrypoint: provided.Entrypoint, Sandbox: contracts.ActionSandbox{Runtime: SandboxMemberProvided},
		TimeoutSeconds: provided.TimeoutSeconds, ManifestSHA256: provided.ManifestSHA256, PublisherSignature: provided.PublisherSignature,
		MemberProvided: &provided.Sandbox}
	if provided.RegistryArtifact != nil {
		descriptor.RegistryArtifact = *provided.RegistryArtifact
	}
	return nil
}

func (descriptor SeatRunDescriptor) MarshalJSON() ([]byte, error) {
	type plain SeatRunDescriptor
	if descriptor.MemberProvided == nil {
		return json.Marshal(plain(descriptor))
	}
	provided := memberProvidedDescriptor{Entrypoint: descriptor.Entrypoint, Sandbox: *descriptor.MemberProvided, TimeoutSeconds: descriptor.TimeoutSeconds,
		ManifestSHA256: descriptor.ManifestSHA256, PublisherSignature: descriptor.PublisherSignature}
	if descriptor.RegistryArtifact.URL != "" {
		download := descriptor.RegistryArtifact
		provided.RegistryArtifact = &download
	}
	return json.Marshal(provided)
}

type memberProvidedDescriptor struct {
	Entrypoint         string                            `json:"entrypoint,omitempty"`
	Sandbox            MemberProvidedSandbox             `json:"sandbox"`
	TimeoutSeconds     int64                             `json:"timeout_seconds"`
	RegistryArtifact   *contracts.ActionRegistryArtifact `json:"registry_artifact,omitempty"`
	ManifestSHA256     string                            `json:"manifest_sha256"`
	PublisherSignature string                            `json:"publisher_signature,omitempty"`
}

type SeatSlot struct {
	Slot           string            `json:"slot"`
	Package        string            `json:"package"`
	Version        string            `json:"version"`
	ArtifactSHA256 string            `json:"artifact_sha256"`
	Descriptor     SeatRunDescriptor `json:"descriptor"`
	Consumes       []ConsumedPort    `json:"consumes"`
	Produces       []ProducedPort    `json:"produces"`
	Config         json.RawMessage   `json:"config"`

	Models map[string]BoundModel `json:"models,omitempty"`
}

type SessionStep struct {
	Phase  string  `json:"phase"`
	StepID string  `json:"step_id"`
	Slot   *string `json:"slot"`
	Duty   string  `json:"duty"`
}

type SeatSession struct {
	Protocol      string        `json:"protocol"`
	Steps         []SessionStep `json:"steps"`
	Features      []string      `json:"features"`
	ConfigVersion int64         `json:"config_version"`
}

type Install struct {
	Object   string      `json:"object"`
	Version  int64       `json:"version"`
	Artifact ArtifactRef `json:"artifact"`
}

type SeatStart struct {
	HostHeader
	SeatID   string     `json:"seat_id"`
	Role     string     `json:"role"`
	Lifetime string     `json:"lifetime"`
	Backend  string     `json:"backend"`
	Holder   SeatHolder `json:"holder"`
	PlanHash string     `json:"plan_hash"`
	Epoch    int64      `json:"epoch"`

	KeyID string `json:"key_id"`

	EngineKeyID string `json:"engine_key_id"`

	ObjectChannelID *string         `json:"object_channel_id"`
	Permissions     []string        `json:"permissions"`
	Slots           []SeatSlot      `json:"slots"`
	Resources       ResourceRequest `json:"resources"`

	Shape          *ShapeContext `json:"shape,omitempty"`
	Secrets        []string      `json:"secrets,omitempty"`
	Session        *SeatSession  `json:"session"`
	Install        []Install     `json:"install"`
	LogAfter       int64         `json:"log_after"`
	LeaseExpiresAt string        `json:"lease_expires_at"`
}

type TransferSource struct {
	HostHeader
	SeatID     string         `json:"seat_id"`
	TransferID string         `json:"transfer_id"`
	Artifact   ArtifactDigest `json:"artifact"`
	DeadlineAt string         `json:"deadline_at"`
}

type PublishHeld struct {
	HostHeader
	SeatID string `json:"seat_id"`

	Output        string         `json:"output"`
	Artifact      ArtifactDigest `json:"artifact"`
	TransferID    *string        `json:"transfer_id"`
	ChannelID     string         `json:"channel_id"`
	Recipients    []string       `json:"recipients"`
	RetainSeconds int64          `json:"retain_seconds"`

	DeadlineAt string `json:"deadline_at"`
}

type SeatStop struct {
	HostHeader
	SeatID       string `json:"seat_id"`
	Reason       string `json:"reason"`
	GraceSeconds int64  `json:"grace_seconds"`
}

type StepRef struct {
	Phase  string `json:"phase"`
	Round  int64  `json:"round"`
	StepID string `json:"step_id"`
}

type InvokeInput struct {
	Port      string        `json:"port"`
	Artifacts []ArtifactRef `json:"artifacts"`
	Weights   []float64     `json:"weights,omitempty"`
}

type Delivery struct {
	Transport  string     `json:"transport"`
	TransferID string     `json:"transfer_id,omitempty"`
	To         []Endpoint `json:"to"`
}

type OutputDeliveries struct {
	Port       string     `json:"port"`
	Shard      *int64     `json:"shard,omitempty"`
	Deliveries []Delivery `json:"deliveries"`
}

type Part struct {
	Index int64 `json:"index"`
	Count int64 `json:"count"`
}

type InvokeContext struct {
	MemberIndex   int64           `json:"member_index"`
	CohortSize    int64           `json:"cohort_size"`
	ConfigVersion int64           `json:"config_version"`
	Item          json.RawMessage `json:"item,omitempty"`
	Part          *Part           `json:"part,omitempty"`

	Shape *ShapeContext `json:"shape,omitempty"`
}

type ShapeContext struct {
	Decision int64  `json:"decision"`
	Kind     string `json:"kind"`
	Seats    int64  `json:"seats"`
	GPUs     struct {
		Count  int64 `json:"count"`
		Offset int64 `json:"offset"`
		Total  int64 `json:"total"`
	} `json:"gpus"`
	Outer string `json:"outer"`
}

type TaskInvoke struct {
	HostHeader
	StepRef
	SeatID string `json:"seat_id"`

	Epoch           int64              `json:"epoch"`
	Self            Endpoint           `json:"self"`
	InvocationID    string             `json:"invocation_id"`
	Attempt         int64              `json:"attempt"`
	Slot            string             `json:"slot"`
	InvokedSequence int64              `json:"invoked_sequence"`
	Inputs          []InvokeInput      `json:"inputs"`
	Outputs         []OutputDeliveries `json:"outputs"`
	Config          json.RawMessage    `json:"config"`
	Context         InvokeContext      `json:"context"`
	DeadlineAt      *string            `json:"deadline_at"`
	LeaseExpiresAt  string             `json:"lease_expires_at"`

	NodeID string `json:"node_id,omitempty"`
}

type TaskCancel struct {
	HostHeader
	SeatID        string   `json:"seat_id"`
	InvocationIDs []string `json:"invocation_ids"`
	Reason        string   `json:"reason"`
	GraceSeconds  int64    `json:"grace_seconds"`
}

type TaskStop struct {
	HostHeader
	SeatID        string   `json:"seat_id"`
	InvocationIDs []string `json:"invocation_ids"`
	DeadlineAt    string   `json:"deadline_at"`
}

type StagedArtifact struct {
	Path     string      `json:"path"`
	Artifact ArtifactRef `json:"artifact"`
}

type SessionSignal struct {
	HostHeader
	SeatID    string             `json:"seat_id"`
	Epoch     int64              `json:"epoch"`
	Self      Endpoint           `json:"self"`
	Frame     json.RawMessage    `json:"frame"`
	Artifacts []StagedArtifact   `json:"artifacts"`
	Outputs   []OutputDeliveries `json:"outputs"`
}

type SeatAck struct {
	Type           string   `json:"type"`
	SchemaVersion  string   `json:"schema_version"`
	MessageID      string   `json:"message_id"`
	AckedMessageID *string  `json:"acked_message_id"`
	RunID          *string  `json:"run_id"`
	SeatID         *string  `json:"seat_id"`
	Accepted       bool     `json:"accepted"`
	Error          *Failure `json:"error"`
}

type TaskAck struct {
	Type           string   `json:"type"`
	SchemaVersion  string   `json:"schema_version"`
	MessageID      string   `json:"message_id"`
	AckedMessageID *string  `json:"acked_message_id"`
	RunID          *string  `json:"run_id"`
	SeatID         *string  `json:"seat_id"`
	InvocationID   *string  `json:"invocation_id"`
	Accepted       bool     `json:"accepted"`
	Error          *Failure `json:"error"`
}

type HeldPublication struct {
	PublicationID string `json:"publication_id"`
	ChannelID     string `json:"channel_id"`
}

type PublishHeldAck struct {
	Type           string           `json:"type"`
	SchemaVersion  string           `json:"schema_version"`
	MessageID      string           `json:"message_id"`
	AckedMessageID *string          `json:"acked_message_id"`
	RunID          *string          `json:"run_id"`
	SeatID         *string          `json:"seat_id"`
	Accepted       bool             `json:"accepted"`
	Publication    *HeldPublication `json:"publication"`
	Error          *Failure         `json:"error"`
}

type HeartbeatSeat struct {
	RunID   string  `json:"run_id"`
	SeatID  string  `json:"seat_id"`
	Status  string  `json:"status"`
	Running *string `json:"running"`

	Relocate bool `json:"relocate,omitempty"`
}

type SeatHeartbeat struct {
	Type          string          `json:"type"`
	SchemaVersion string          `json:"schema_version"`
	MessageID     string          `json:"message_id"`
	SentAt        string          `json:"sent_at"`
	Seats         []HeartbeatSeat `json:"seats"`
}

type SeatProgress struct {
	Type          string             `json:"type"`
	SchemaVersion string             `json:"schema_version"`
	MessageID     string             `json:"message_id"`
	RunID         string             `json:"run_id"`
	SeatID        string             `json:"seat_id"`
	SentAt        string             `json:"sent_at"`
	InvocationID  string             `json:"invocation_id,omitempty"`
	Occurrence    *StepRef           `json:"occurrence,omitempty"`
	Part          *Part              `json:"part,omitempty"`
	Phase         string             `json:"phase"`
	Transfers     []ProgressTransfer `json:"transfers"`
	Steps         *ProgressCount     `json:"steps,omitempty"`
	Epochs        *ProgressCount     `json:"epochs,omitempty"`
	Metrics       map[string]float64 `json:"metrics,omitempty"`
	Sample        *ProgressSample    `json:"sample,omitempty"`
}

type ProgressTransfer struct {
	Port       string `json:"port"`
	Direction  string `json:"direction"`
	DoneBytes  int64  `json:"done_bytes"`
	TotalBytes *int64 `json:"total_bytes"`
}

type ProgressCount struct {
	Done  int64  `json:"done"`
	Total *int64 `json:"total"`
}

type ProgressSample struct {
	Step int64  `json:"step"`
	Text string `json:"text"`
}

type SeatLease struct {
	RunID          string
	SeatID         string
	Renewed        bool
	LeaseExpiresAt string
	Reason         string
}

func (lease SeatLease) MarshalJSON() ([]byte, error) {
	if lease.Renewed {
		return json.Marshal(struct {
			RunID          string `json:"run_id"`
			SeatID         string `json:"seat_id"`
			Renewed        bool   `json:"renewed"`
			LeaseExpiresAt string `json:"lease_expires_at"`
		}{lease.RunID, lease.SeatID, true, lease.LeaseExpiresAt})
	}
	return json.Marshal(struct {
		RunID   string `json:"run_id"`
		SeatID  string `json:"seat_id"`
		Renewed bool   `json:"renewed"`
		Reason  string `json:"reason"`
	}{lease.RunID, lease.SeatID, false, lease.Reason})
}

func (lease *SeatLease) UnmarshalJSON(data []byte) error {
	var raw struct {
		RunID          string `json:"run_id"`
		SeatID         string `json:"seat_id"`
		Renewed        bool   `json:"renewed"`
		LeaseExpiresAt string `json:"lease_expires_at"`
		Reason         string `json:"reason"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*lease = SeatLease{RunID: raw.RunID, SeatID: raw.SeatID, Renewed: raw.Renewed, LeaseExpiresAt: raw.LeaseExpiresAt, Reason: raw.Reason}
	return nil
}

type SeatHeartbeatAck struct {
	Type           string      `json:"type"`
	SchemaVersion  string      `json:"schema_version"`
	AckedMessageID *string     `json:"acked_message_id"`
	Accepted       bool        `json:"accepted"`
	Error          *Failure    `json:"error"`
	Leases         []SeatLease `json:"leases"`
}

const (
	FrameInit                 = "init"
	FrameVersionAvailable     = "version.available"
	FrameStepOpen             = "step.open"
	FrameMergeRequest         = "merge.request"
	FrameStepClosed           = "step.closed"
	FrameDataGranted          = "data.granted"
	FrameControl              = "control"
	FrameContributionObserved = "contribution.observed"
	FrameShutdown             = "shutdown"
	FrameReady                = "ready"
	FrameStepResult           = "step.result"
	FrameMergeResult          = "merge.result"
	FrameVersionInstalled     = "version.installed"
	FrameScore                = "score"
	FrameMetrics              = "metrics"
	FrameLog                  = "log"
	FrameFailed               = "failed"
)

type FrameInitMessage struct {
	Type            string        `json:"type"`
	Protocol        string        `json:"protocol"`
	RunID           string        `json:"run_id"`
	SeatID          string        `json:"seat_id"`
	Role            string        `json:"role"`
	Permissions     []string      `json:"permissions"`
	Steps           []SessionStep `json:"steps"`
	Features        []string      `json:"features"`
	ConfigPath      string        `json:"config_path"`
	ConfigVersion   int64         `json:"config_version"`
	StateDirectory  string        `json:"state_directory"`
	OutputDirectory string        `json:"output_directory"`

	SeatSocket *string `json:"seat_socket,omitempty"`
}

type FrameVersionAvailableMessage struct {
	Type      string `json:"type"`
	Object    string `json:"object"`
	Version   int64  `json:"version"`
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

type FrameInput struct {
	Port  string   `json:"port"`
	Paths []string `json:"paths"`
}

type FrameStepOpenMessage struct {
	Type string `json:"type"`
	StepRef
	Slot          *string         `json:"slot"`
	Duty          string          `json:"duty"`
	Inputs        []FrameInput    `json:"inputs"`
	DeadlineAt    *string         `json:"deadline_at"`
	ConfigVersion int64           `json:"config_version"`
	Item          json.RawMessage `json:"item,omitempty"`
	Part          *Part           `json:"part,omitempty"`

	Object string `json:"object,omitempty"`

	Shards []SeatPart `json:"shards,omitempty"`

	Context *StepContext `json:"context,omitempty"`
}

type StepContext struct {
	Shape ShapeContext `json:"shape"`
}

type SeatPart struct {
	Shard int64    `json:"shard"`
	Range [2]int64 `json:"range"`
}

type MergeContribution struct {
	ContributionSequence int64   `json:"contribution_sequence"`
	Item                 *int64  `json:"item,omitempty"`
	SeatID               string  `json:"seat_id"`
	Path                 string  `json:"path"`
	SHA256               string  `json:"sha256"`
	BaseVersion          int64   `json:"base_version"`
	Units                int64   `json:"units"`
	Weight               float64 `json:"weight"`
}

type FrameMergeRequestMessage struct {
	Type string `json:"type"`
	StepRef
	Object      string `json:"object"`
	NodeID      string `json:"node_id,omitempty"`
	BaseVersion int64  `json:"base_version"`

	ClosedSequence int64 `json:"closed_sequence"`

	Version           *int64              `json:"version"`
	Contributions     []MergeContribution `json:"contributions"`
	ContributionsFile string              `json:"contributions_file,omitempty"`
	OutputPath        string              `json:"output_path"`
}

type FrameStepClosedMessage struct {
	Type string `json:"type"`
	StepRef
	Outcome string `json:"outcome"`
}

type FrameGrant struct {
	GrantID   string `json:"grant_id"`
	UnitID    string `json:"unit_id"`
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Units     int64  `json:"units"`
}

type FrameDataGrantedMessage struct {
	Type   string       `json:"type"`
	Clock  int64        `json:"clock"`
	Grants []FrameGrant `json:"grants"`
}

type FrameControlMessage struct {
	Type          string         `json:"type"`
	Kind          string         `json:"kind"`
	ConfigVersion *int64         `json:"config_version,omitempty"`
	Values        map[string]any `json:"values,omitempty"`
	ApplyAtClock  *int64         `json:"apply_at_clock,omitempty"`
}

type FrameContributionObservedMessage struct {
	Type string `json:"type"`
	StepRef
	ContributionSequence int64  `json:"contribution_sequence"`
	Item                 *int64 `json:"item,omitempty"`
	SeatID               string `json:"seat_id"`
	Path                 string `json:"path"`
	SHA256               string `json:"sha256"`
}

type FrameShutdownMessage struct {
	Type         string `json:"type"`
	Reason       string `json:"reason"`
	GraceSeconds int64  `json:"grace_seconds"`
}

type FrameReadyMessage struct {
	Type     string `json:"type"`
	Protocol string `json:"protocol"`
}

type FrameOutput struct {
	Port  string `json:"port"`
	Path  string `json:"path"`
	Shard *int64 `json:"shard,omitempty"`
}

type FrameStepResultMessage struct {
	Type string `json:"type"`
	StepRef
	Outputs     []FrameOutput      `json:"outputs"`
	Metrics     map[string]float64 `json:"metrics"`
	Units       int64              `json:"units"`
	BaseVersion int64              `json:"base_version"`

	Part *Part `json:"part,omitempty"`
}

type FrameMergeResultMessage struct {
	Type string `json:"type"`
	StepRef
	Object  string             `json:"object"`
	NodeID  string             `json:"node_id,omitempty"`
	Path    string             `json:"path"`
	Metrics map[string]float64 `json:"metrics"`
}

type FrameVersionInstalledMessage struct {
	Type    string `json:"type"`
	Object  string `json:"object"`
	Version int64  `json:"version"`
}

type FrameScoreMessage struct {
	Type string `json:"type"`

	Phase                string `json:"phase,omitempty"`
	StepID               string `json:"step_id"`
	Round                int64  `json:"round"`
	ContributionSequence int64  `json:"contribution_sequence"`
	Item                 *int64 `json:"item,omitempty"`
	Value                int64  `json:"value"`
	Method               string `json:"method,omitempty"`
}

type FrameMetricsMessage struct {
	Type    string             `json:"type"`
	Metrics map[string]float64 `json:"metrics"`
}

type FrameLogMessage struct {
	Type    string `json:"type"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

type FrameFailedMessage struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type EntryHolder struct {
	Kind      string `json:"kind"`
	MemberID  string `json:"member_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	KeyPrefix string `json:"key_prefix,omitempty"`
}

type Author struct {
	Kind   string       `json:"kind"`
	SeatID string       `json:"seat_id,omitempty"`
	Holder *EntryHolder `json:"holder,omitempty"`
	Hotkey string       `json:"hotkey,omitempty"`
	KeyID  string       `json:"key_id"`
}

type Entry struct {
	SchemaVersion string          `json:"schema_version"`
	RunID         string          `json:"run_id"`
	PlanHash      string          `json:"plan_hash"`
	EntryID       string          `json:"entry_id"`
	Author        Author          `json:"author"`
	Epoch         int64           `json:"epoch"`
	AuthoredAt    string          `json:"authored_at"`
	Kind          string          `json:"kind"`
	Payload       json.RawMessage `json:"payload"`
}

const (
	EntryMemberReady           = "member.ready"
	EntryMemberLeft            = "member.left"
	EntryMemberHeartbeat       = "member.heartbeat"
	EntryTaskCompleted         = "task.completed"
	EntryTaskFailed            = "task.failed"
	EntryContributionPublished = "contribution.published"
	EntryOutputsPublished      = "outputs.published"
	EntryVersionPublished      = "version.published"
	EntryVersionInstalled      = "version.installed"
	EntryMetric                = "metric"
	EntryScoreSubmitted        = "score.submitted"
	EntryMergeCompleted        = "merge.completed"
	EntryContributionDropped   = "contribution.dropped"
	EntryReportsBatched        = "reports.batched"
)

type MemberReady struct {
	SeatID    string           `json:"seat_id"`
	Protocol  *string          `json:"protocol"`
	Installed map[string]int64 `json:"installed"`
}

type MemberLeft struct {
	SeatID  string   `json:"seat_id"`
	Reason  string   `json:"reason"`
	Failure *Failure `json:"failure"`
}

type MemberHeartbeat struct {
	SeatID string `json:"seat_id"`
	Status string `json:"status"`
}

type PortArtifact struct {
	Port     string         `json:"port"`
	Artifact ArtifactDigest `json:"artifact"`
}

type TaskCompleted struct {
	StepRef
	InvocationID string             `json:"invocation_id"`
	SeatID       string             `json:"seat_id"`
	Outputs      []PortArtifact     `json:"outputs"`
	Metrics      map[string]float64 `json:"metrics"`
	Units        int64              `json:"units"`
	WallSeconds  float64            `json:"wall_seconds"`
}

type TaskFailure struct {
	Code      string  `json:"code"`
	Detail    *string `json:"detail"`
	Retryable bool    `json:"retryable"`
}

type TaskFailed struct {
	StepRef
	InvocationID string      `json:"invocation_id"`
	SeatID       string      `json:"seat_id"`
	Failure      TaskFailure `json:"failure"`
	WallSeconds  float64     `json:"wall_seconds"`
}

type ContributionPublished struct {
	StepRef
	SeatID      string             `json:"seat_id"`
	Artifact    *ArtifactDigest    `json:"artifact,omitempty"`
	Parts       []ShardArtifact    `json:"parts,omitempty"`
	BaseVersion int64              `json:"base_version"`
	Units       int64              `json:"units"`
	Metrics     map[string]float64 `json:"metrics"`
	GrantIDs    []string           `json:"grant_ids"`
}

type ShardArtifact struct {
	Shard    int64          `json:"shard"`
	Artifact ArtifactDigest `json:"artifact"`
}

type OutputsPublished struct {
	StepRef
	SeatID string  `json:"seat_id"`
	Slot   *string `json:"slot"`
	Duty   string  `json:"duty"`

	Part        *Part              `json:"part,omitempty"`
	Outputs     []PortArtifact     `json:"outputs"`
	Metrics     map[string]float64 `json:"metrics"`
	Units       int64              `json:"units"`
	BaseVersion int64              `json:"base_version"`
}

type VersionPublished struct {
	StepRef
	SeatID         string         `json:"seat_id"`
	Object         string         `json:"object"`
	Version        int64          `json:"version"`
	Artifact       ArtifactDigest `json:"artifact"`
	ClosedSequence *int64         `json:"closed_sequence"`
}

type VersionInstalled struct {
	SeatID  string `json:"seat_id"`
	Object  string `json:"object"`
	Version int64  `json:"version"`
}

type Metric struct {
	SeatID  string             `json:"seat_id"`
	Round   int64              `json:"round"`
	Metrics map[string]float64 `json:"metrics"`
}

type Score struct {
	ContributionSequence int64  `json:"contribution_sequence"`
	Item                 *int64 `json:"item,omitempty"`
	Value                int64  `json:"value"`
}

type ScoreSubmitted struct {
	SeatID string  `json:"seat_id"`
	StepID string  `json:"step_id"`
	Round  int64   `json:"round"`
	Scores []Score `json:"scores"`
	Method *string `json:"method"`

	Phase string `json:"phase,omitempty"`
}

type MergeCompleted struct {
	StepRef
	SeatID   string             `json:"seat_id"`
	NodeID   string             `json:"node_id"`
	Artifact ArtifactDigest     `json:"artifact"`
	Metrics  map[string]float64 `json:"metrics"`
}

const DropInputUnavailable = "input_unavailable"

const MaxDropDetail = 512

type ContributionDropped struct {
	StepRef
	SeatID               string `json:"seat_id"`
	NodeID               string `json:"node_id,omitempty"`
	ContributionSequence int64  `json:"contribution_sequence"`
	Item                 *int64 `json:"item,omitempty"`
	Contributor          string `json:"contributor"`
	Cause                string `json:"cause"`
	Detail               string `json:"detail"`
}

type ReportsBatched struct {
	StepRef
	SeatID string          `json:"seat_id"`
	Items  []BatchedReport `json:"items"`
}

type BatchedReport struct {
	Kind         string
	InvocationID string
	SeatID       string
	Outputs      []PortArtifact
	Metrics      map[string]float64
	Units        int64
	WallSeconds  float64
	Failure      TaskFailure
	Artifact     *ArtifactDigest
	Parts        []ShardArtifact
	BaseVersion  int64
	GrantIDs     []string
}

func (report BatchedReport) MarshalJSON() ([]byte, error) {
	switch report.Kind {
	case EntryTaskCompleted:
		return json.Marshal(struct {
			Kind         string             `json:"kind"`
			InvocationID string             `json:"invocation_id"`
			SeatID       string             `json:"seat_id"`
			Outputs      []PortArtifact     `json:"outputs"`
			Metrics      map[string]float64 `json:"metrics"`
			Units        int64              `json:"units"`
			WallSeconds  float64            `json:"wall_seconds"`
		}{report.Kind, report.InvocationID, report.SeatID, report.Outputs, report.Metrics, report.Units, report.WallSeconds})
	case EntryTaskFailed:
		return json.Marshal(struct {
			Kind         string      `json:"kind"`
			InvocationID string      `json:"invocation_id"`
			SeatID       string      `json:"seat_id"`
			Failure      TaskFailure `json:"failure"`
			WallSeconds  float64     `json:"wall_seconds"`
		}{report.Kind, report.InvocationID, report.SeatID, report.Failure, report.WallSeconds})
	case EntryContributionPublished:
		return json.Marshal(struct {
			Kind        string             `json:"kind"`
			SeatID      string             `json:"seat_id"`
			Artifact    *ArtifactDigest    `json:"artifact,omitempty"`
			Parts       []ShardArtifact    `json:"parts,omitempty"`
			BaseVersion int64              `json:"base_version"`
			Units       int64              `json:"units"`
			Metrics     map[string]float64 `json:"metrics"`
			GrantIDs    []string           `json:"grant_ids"`
		}{report.Kind, report.SeatID, report.Artifact, report.Parts, report.BaseVersion, report.Units, report.Metrics, report.GrantIDs})
	}
	return nil, fmt.Errorf("runcontrol: %q is not a batched report kind", report.Kind)
}

func (report *BatchedReport) UnmarshalJSON(data []byte) error {
	var raw struct {
		Kind         string             `json:"kind"`
		InvocationID string             `json:"invocation_id"`
		SeatID       string             `json:"seat_id"`
		Outputs      []PortArtifact     `json:"outputs"`
		Metrics      map[string]float64 `json:"metrics"`
		Units        int64              `json:"units"`
		WallSeconds  float64            `json:"wall_seconds"`
		Failure      TaskFailure        `json:"failure"`
		Artifact     *ArtifactDigest    `json:"artifact"`
		Parts        []ShardArtifact    `json:"parts"`
		BaseVersion  int64              `json:"base_version"`
		GrantIDs     []string           `json:"grant_ids"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*report = BatchedReport(raw)
	return nil
}

type Record struct {
	Sequence     int64  `json:"sequence"`
	PreviousHash string `json:"previous_hash"`
	RecordedAt   string `json:"recorded_at"`
	BodyBase64   string `json:"body_base64"`
	BodyHash     string `json:"body_hash"`
	Signature    string `json:"signature"`
	RecordHash   string `json:"record_hash"`
}
