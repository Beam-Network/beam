package contracts

type HTTPEndpoint struct {
	URL     string            `json:"url"`
	Method  string            `json:"method,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

const (
	UploadProtocolPresignedPut      = "presigned_put"
	UploadProtocolAuthenticatedPart = "authenticated_part_v1"
	UploadProtocolAuthenticatedForm = "authenticated_form_v1"

	UploadProfileBox = "box"
)

const TransferBufferOverheadBytes = 4 << 20

const AuthenticatedPartProbeBytes = 32 << 20

type TransferPart struct {
	ETagRequired   bool         `json:"etag_required,omitempty"`
	Index          int          `json:"index"`
	Source         HTTPEndpoint `json:"source"`
	Destination    HTTPEndpoint `json:"destination"`
	SourceRange    bool         `json:"source_range,omitempty"`
	Offset         int64        `json:"offset,omitempty"`
	Length         int64        `json:"length,omitempty"`
	ExpectedSHA256 string       `json:"expected_sha256,omitempty"`

	Protocol    string         `json:"protocol,omitempty"`
	Profile     string         `json:"profile,omitempty"`
	Digest      *UploadDigest  `json:"digest,omitempty"`
	Receipt     *UploadReceipt `json:"receipt,omitempty"`
	MaxAttempts int            `json:"max_attempts,omitempty"`
	Form        *UploadForm    `json:"form,omitempty"`
}

func (part TransferPart) Authenticated() bool {
	return part.Protocol == UploadProtocolAuthenticatedPart || part.Protocol == UploadProtocolAuthenticatedForm
}

type UploadDigest struct {
	Algorithm string `json:"algorithm"`
	Header    string `json:"header"`
	Format    string `json:"format"`
}

type UploadReceipt struct {
	Path   string   `json:"path"`
	Fields []string `json:"fields"`
}

type UploadForm struct {
	Attributes string `json:"attributes"`
	FileField  string `json:"file_field"`
	Filename   string `json:"filename"`
}

type MultipartTransfer struct {
	Parts []TransferPart `json:"parts"`

	Fanout bool `json:"fanout,omitempty"`
}

const FanoutDestinationConcurrency = 8

const FanoutCheckpointSchema = "beam.transfer.fanout/1"

type FanoutCheckpoint struct {
	Bytes   int64             `json:"bytes"`
	Outputs map[string]string `json:"outputs"`
}

const DistributionProtocol = "beam.transfer.range/1"

type DistributionChild struct {
	WorkerID       string   `json:"worker_id"`
	NodeID         string   `json:"node_id"`
	StandbyNodeIDs []string `json:"standby_node_ids,omitempty"`
}

type DistributionDestination struct {
	DestinationID string       `json:"destination_id"`
	Endpoint      HTTPEndpoint `json:"endpoint"`
}

type DistributionTransfer struct {
	TransferID     string                    `json:"transfer_id"`
	CircuitID      string                    `json:"circuit_id,omitempty"`
	Root           bool                      `json:"root"`
	Source         *HTTPEndpoint             `json:"source,omitempty"`
	ParentNodeID   string                    `json:"parent_node_id,omitempty"`
	Children       []DistributionChild       `json:"children,omitempty"`
	Destinations   []DistributionDestination `json:"destinations,omitempty"`
	Offset         int64                     `json:"offset,omitempty"`
	Length         int64                     `json:"length"`
	ExpectedSHA256 string                    `json:"expected_sha256,omitempty"`
}

const ActionRuntimeSourceSystem = "beam-action-runtime"

const (
	ActionResultExitCode  = "action_exit_code"
	ActionResultRetryable = "action_retryable"
)

type ActionExecution struct {
	TaskID            string                   `json:"task_id"`
	ActionPackageName string                   `json:"action_package_name"`
	ActionVersion     string                   `json:"action_version,omitempty"`
	Entrypoint        string                   `json:"entrypoint"`
	ArtifactSHA256    string                   `json:"artifact_sha256"`
	TimeoutSeconds    int64                    `json:"timeout_seconds,omitempty"`
	Input             map[string]any           `json:"input,omitempty"`
	Config            map[string]any           `json:"config,omitempty"`
	RegistryArtifact  *ActionRegistryArtifact  `json:"registry_artifact,omitempty"`
	SecretBroker      *ActionSecretBroker      `json:"secret_broker,omitempty"`
	ArtifactPublisher *ActionArtifactPublisher `json:"artifact_publisher,omitempty"`
	Sandbox           ActionSandbox            `json:"sandbox"`
	HostRPCMethods    []string                 `json:"host_rpc_methods,omitempty"`

	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	SHMBytes    int64 `json:"shm_bytes,omitempty"`

	ImagePull bool `json:"image_pull,omitempty"`
}

type ActionRegistryArtifact struct {
	URL                string            `json:"url"`
	Headers            map[string]string `json:"headers,omitempty"`
	MediaType          string            `json:"media_type,omitempty"`
	SizeBytes          int64             `json:"size_bytes,omitempty"`
	PublisherPublicKey string            `json:"publisher_public_key,omitempty"`
	PublisherSignature string            `json:"publisher_signature,omitempty"`
}

type ActionSecretBroker struct {
	Endpoint     string   `json:"endpoint"`
	BearerToken  string   `json:"bearer_token"`
	AllowedNames []string `json:"allowed_names,omitempty"`
}

type ActionArtifactPublisher struct {
	Endpoint         string            `json:"endpoint"`
	BearerToken      string            `json:"bearer_token"`
	Headers          map[string]string `json:"headers,omitempty"`
	MaxArtifactBytes int64             `json:"max_artifact_bytes,omitempty"`
}

type ActionSandbox struct {
	Runtime    string   `json:"runtime"`
	OCIImage   string   `json:"oci_image,omitempty"`
	Command    []string `json:"command,omitempty"`
	Fuel       uint64   `json:"fuel,omitempty"`
	LegacyNode bool     `json:"legacy_node,omitempty"`
}

type TunnelAssignment struct {
	TunnelID      string            `json:"tunnel_id"`
	Mode          string            `json:"mode"`
	Protocol      string            `json:"protocol"`
	ListenAddress string            `json:"listen_address"`
	Target        string            `json:"target"`
	IngressToken  string            `json:"ingress_token,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

type RoomAssignment struct {
	RoomID             string            `json:"room_id"`
	Role               string            `json:"role"`
	Protocol           string            `json:"protocol"`
	ListenAddress      string            `json:"listen_address"`
	Members            map[string]string `json:"members"`
	MaxDatagramBytes   int               `json:"max_datagram_bytes,omitempty"`
	IdleTimeoutSeconds int64             `json:"idle_timeout_seconds,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

type ArtifactPublication struct {
	ArtifactID string `json:"artifact_id"`
	Path       string `json:"path"`
	MediaType  string `json:"media_type,omitempty"`
	TTLSeconds int64  `json:"ttl_seconds"`
}
