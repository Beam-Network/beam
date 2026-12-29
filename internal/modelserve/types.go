package modelserve

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	SchemaID = "beam-predict/v2"

	ProgramProtocol = "beam-predict-program/v2"

	Capability = "model-serving/v2"

	JobCapability = "model-serving.job/v2"

	MediaCapability = "model-serving.media/v2"

	ContainerCapability = "model-serving.container/v2"

	ContainerNvidiaCapability = "model-serving.container.nvidia/v2"

	IdleNeverCapability = "model-serving.idle-never/v2"

	HostCapability = "model-serving.host/v2"

	EnvHostRuntime = "BEAM_SERVE_HOST_RUNTIME"

	EnvHostPython = "BEAM_SERVE_HOST_PYTHON"

	EnvHostUV = "BEAM_SERVE_HOST_UV"

	EnvHFEndpoint = "BEAM_SERVE_HF_ENDPOINT"

	EnvHubOrigins = "BEAM_SERVE_HUB_ORIGINS"

	EnvModelDir = "BEAM_SERVE_MODEL_DIR"

	EnvPersistCacheMiB = "BEAM_SERVE_PERSIST_CACHE_MIB"

	EnvSharedMetalCache = "BEAM_SERVE_SHARED_METAL_CACHE"

	DefaultIdleSeconds = 900

	stoppedRetention = time.Hour
)

const (
	MaxInlineFieldBytes = 150 << 10

	MaxControlFrameBytes = 256 << 10

	MaxProgramLineBytes = MaxControlFrameBytes

	MaxManifestBytes = 128 << 10

	MaxSchemaDepth = 32

	MaxFileBytes int64 = 4 << 30

	MaxOperations = 32

	MaxConcurrency = 64

	MaxFormats = 16

	MaxOperationExamples = 8

	MaxOperationLabelChars = 32

	MaxExampleFileBytes = 256 << 10

	MaxModelFiles = 256

	MaxModelPathChars = 512

	MaxDeltaBytes = 64 << 10

	MaxStreamFields = 4

	DeltaInterval = 400 * time.Millisecond

	StreamDeltaInterval = 50 * time.Millisecond

	MaxJobPreviewBytes = 128 << 10

	MaxJobPreviewDataChars = (MaxJobPreviewBytes + 2) / 3 * 4

	JobPreviewInterval = 200 * time.Millisecond
)

const (
	OperationStart       = "serve.start"
	OperationCall        = "serve.call"
	OperationJob         = "serve.job"
	OperationMediaAttach = "serve.media.attach"
	OperationMediaDetach = "serve.media.detach"
	OperationCancel      = "serve.cancel"
	OperationStop        = "serve.stop"
	OperationStatus      = "serve.status"

	OperationRecordRead   = "serve.record.read"
	OperationRecordDelete = "serve.record.delete"
)

var Operations = []string{OperationStart, OperationCall, OperationJob, OperationMediaAttach, OperationMediaDetach, OperationCancel, OperationStop, OperationStatus,
	OperationRecordRead, OperationRecordDelete}

const (
	ModeCall   = "call"
	ModeStream = "stream"
	ModeJob    = "job"
	ModeMedia  = "media"
)

var (
	Modes = []string{ModeCall, ModeStream, ModeJob, ModeMedia}

	Widgets = []string{"chat", "form", "text", "markdown", "json", "table", "file", "image", "video", "audio", "boxes", "labels", "dataset", "live", "meta", "reasoning"}

	FileResizes = []string{"fit"}

	OperationRoles = []string{"info"}

	PreviewMediaTypes = []string{"image/jpeg", "image/webp", "image/png"}

	MediaKinds = []string{"video", "audio"}

	EntryPicks = []string{"shallowest", "smallest", "largest"}

	GPUKinds = []string{"none", "nvidia", "apple-metal"}

	SchemaExtensions = []string{"x-beam-file", "x-beam-media", "x-beam-widget", "x-beam-over", "x-beam-stream"}
)

const (
	CodeForbidden          = "serve_forbidden"
	CodeRuntimeUnavailable = "serve_runtime_unavailable"

	CodeChainUnavailable = "chain_unavailable"
	CodeChainFailed      = "chain_failed"
	CodeModelUnavailable = "serve_model_unavailable"
	CodeHFGated          = "hf_gated"
	CodeHFDownloadFailed = "hf_download_failed"
	CodeProgramFailed    = "serve_program_failed"
	CodeCapacity         = "serve_capacity"
	CodeNotFound         = "serve_not_found"
	CodeBusy             = "serve_busy"
	CodeInputInvalid     = "serve_input_invalid"
	CodeOperationUnknown = "serve_operation_unknown"
	CodeModeUnavailable  = "serve_mode_unavailable"
	CodeMediaUnavailable = "serve_media_unavailable"

	CodeOutputUploadFailed = "serve_output_upload_failed"

	CodeInputUnavailable = "serve_input_unavailable"

	CodeInputCorrupt = "serve_input_corrupt"

	CodeKeepUnsupported = "serve_keep_unsupported"

	CodeMediaProcessForbidden = "media_process_forbidden"

	CodeLeaseExpired = "serve_lease_expired"

	CodeProgramNotAllowed = "program_not_allowed"
	CodeRuntimeNotAllowed = "runtime_not_allowed"
	CodeMemoryCap         = "memory_cap"
	CodeSessionCap        = "session_cap"
)

var ErrorCodes = []string{CodeForbidden, CodeRuntimeUnavailable, CodeModelUnavailable, CodeHFGated, CodeHFDownloadFailed,
	CodeProgramFailed, CodeCapacity, CodeNotFound, CodeBusy, CodeInputInvalid, CodeOperationUnknown, CodeModeUnavailable, CodeMediaUnavailable, CodeOutputUploadFailed, CodeInputUnavailable, CodeInputCorrupt, CodeLeaseExpired,
	CodeProgramNotAllowed, CodeRuntimeNotAllowed, CodeMemoryCap, CodeSessionCap}

type Error struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ErrorCode() string { return e.Code }

func (e *Error) ErrorRetryable() bool { return e.Retryable }

func failf(code string, retryable bool, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Retryable: retryable}
}

func codeOf(err error, fallback string) *Error {
	var coded *Error
	if errors.As(err, &coded) {
		return coded
	}
	return &Error{Code: fallback, Message: err.Error(), Retryable: true}
}

type Authorization struct {
	Serve bool

	Host bool

	Scope string

	Consent *RoomConsent

	Files RoomFiles

	Media MediaRoom
}

type RoomConsent struct {
	Programs []string

	Runtimes []string

	MemoryMiB int64

	MaxSessions int
}

func ProgramPatternValid(entry string) bool {
	return packagePattern.MatchString(entry) || scopePattern.MatchString(entry)
}

func ProgramAllowed(entries []string, pkg string) bool {
	if entries == nil {
		return true
	}
	for _, entry := range entries {
		if entry == pkg || (scopePattern.MatchString(entry) && strings.HasPrefix(pkg, entry+"/")) {
			return true
		}
	}
	return false
}

func RoomScope(roomID, controllerMemberID string) string {
	return "room/" + roomID + "/" + controllerMemberID
}

func (auth Authorization) Room() bool { return auth.Scope != "" }

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
