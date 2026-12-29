package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/registryauth"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

const defaultOutputLimit = 1 << 20

type Config struct {
	CacheRoot                 string
	ScratchRoot               string
	OCIBinary                 string
	WasmtimeBinary            string
	AllowedPermissions        []string
	AllowedHostRPCMethods     []string
	RegistryHosts             []string
	ControlHosts              []string
	TrustedPublisherKeys      []string
	MaximumTimeout            time.Duration
	MemoryLimitMB             int64
	OutputLimitBytes          int64
	MaximumActionBytes        int64
	RequirePublisherSignature bool
	HTTPClient                *http.Client
	SandboxRunner             SandboxRunner

	ActionRuntimeUnsigned bool

	GPUCount int64

	GPULockDirectory string

	GPUGate *GPUGate

	MaxPids int64

	RegistryAuth *registryauth.Store

	ModelCacheBytes int64

	ModelPrefetch               string
	ModelPrefetchBytesPerSecond int64
}

type Handler struct {
	Config Config
	cache  *ArtifactCache
	Runner SandboxRunner
}

func NewHandler(config Config, needsTrustedKey bool) (*Handler, error) {
	if config.ScratchRoot == "" {
		return nil, errors.New("Studio action scratch root is required")
	}
	if config.GPUCount > 0 && !filepath.IsAbs(config.GPULockDirectory) {
		return nil, errors.New("declared GPUs need an absolute GPU lock directory (--gpu-lock-dir)")
	}
	if config.CacheRoot == "" {
		config.CacheRoot = filepath.Join(filepath.Dir(config.ScratchRoot), "action-cache")
	}
	if config.MaximumTimeout <= 0 {
		config.MaximumTimeout = 5 * time.Minute
	}
	if config.MemoryLimitMB <= 0 {
		config.MemoryLimitMB = 128
	}
	if config.OutputLimitBytes <= 0 {
		config.OutputLimitBytes = defaultOutputLimit
	}
	if len(config.AllowedHostRPCMethods) == 0 {
		config.AllowedHostRPCMethods = []string{
			"logger.debug", "logger.info", "logger.warn", "logger.error",
			"state.get", "state.set", "state.patch", "secrets.get", "artifacts.publish",
		}
	}
	if err := os.MkdirAll(config.ScratchRoot, 0o700); err != nil {
		return nil, err
	}
	cache, err := NewArtifactCache(config.CacheRoot, config.HTTPClient, config.MaximumActionBytes,
		config.RequirePublisherSignature, config.RegistryHosts, config.TrustedPublisherKeys)
	if err != nil {
		return nil, err
	}
	if needsTrustedKey && len(cache.trustedPublisherKeys) == 0 {
		return nil, errors.New("at least one trusted action publisher key is required (--action-publisher-keys)")
	}
	runner := config.SandboxRunner
	if runner == nil {
		runner = newStrongSandboxRunner(config.OCIBinary, config.WasmtimeBinary, config.MaxPids, config.RegistryAuth)
	}
	return &Handler{Config: config, cache: cache, Runner: runner}, nil
}

func (h *Handler) Validate(spec domain.Spec, action contracts.ActionExecution) error {
	if action.TaskID == "" || action.ActionPackageName == "" || action.ArtifactSHA256 == "" {
		return errors.New("Studio task, action package, and artifact SHA-256 are required")
	}
	if _, err := NormalizedSHA256(action.ArtifactSHA256); err != nil {
		return err
	}
	for _, permission := range spec.Security.Permissions {
		if !permissionAllowed(h.Config.AllowedPermissions, permission) {
			return fmt.Errorf("Studio permission %q is not allowed by this Worker", permission)
		}
	}
	runtime := action.Sandbox.Runtime
	switch runtime {
	case SandboxOCI:
		if action.RegistryArtifact == nil {
			return errors.New("OCI actions require a registry artifact capability")
		}
		if _, _, _, err := contracts.OCIImageReference(action.Sandbox.OCIImage); err != nil {
			return err
		}
	case SandboxWASI:
		if action.RegistryArtifact == nil {
			return errors.New("WASI actions require a registry artifact capability")
		}

		if action.Entrypoint == "" && isArchiveMediaType(action.RegistryArtifact.MediaType) {
			return errors.New("a WASI archive names its module in entrypoint")
		}
	default:
		return fmt.Errorf("unsupported Studio sandbox runtime %q", runtime)
	}
	if spec.Source.System == contracts.ActionRuntimeSourceSystem &&
		time.Duration(action.TimeoutSeconds)*time.Second > h.Config.MaximumTimeout {
		return fmt.Errorf("action timeout of %d s exceeds this Worker's maximum of %s (--action-max-timeout)",
			action.TimeoutSeconds, h.Config.MaximumTimeout)
	}
	if spec.Resources.GPUCount > 0 && (runtime != SandboxOCI || spec.Resources.GPUCount > h.Config.GPUCount) {
		return fmt.Errorf("action asks for %d GPUs; this Worker gives OCI actions up to %d", spec.Resources.GPUCount, h.Config.GPUCount)
	}
	if spec.Resources.GPUCount > 0 {
		if err := h.Config.GPUGate.Refused(); err != nil {
			return err
		}
	}
	for _, method := range action.HostRPCMethods {
		if !slices.Contains(h.Config.AllowedHostRPCMethods, method) {
			return fmt.Errorf("host RPC method %q is disabled by Worker policy", method)
		}
		if !hostMethodPermitted(method, spec.Security.Permissions) {
			return fmt.Errorf("host RPC method %q is not permitted by the workload", method)
		}
	}
	if slices.Contains(action.HostRPCMethods, "secrets.get") {
		if action.SecretBroker == nil || len(action.SecretBroker.AllowedNames) == 0 {
			return errors.New("secrets.get requires a scoped secret broker capability")
		}
	}
	if slices.Contains(action.HostRPCMethods, "artifacts.publish") && action.ArtifactPublisher == nil {
		return errors.New("artifacts.publish requires an artifact publisher capability")
	}
	if action.RegistryArtifact != nil {
		if err := ValidateCapabilityEndpoint(action.RegistryArtifact.URL, h.Config.RegistryHosts); err != nil {
			return fmt.Errorf("registry artifact: %w", err)
		}
	}
	if action.SecretBroker != nil {
		if err := ValidateCapabilityEndpoint(action.SecretBroker.Endpoint, h.Config.ControlHosts); err != nil {
			return fmt.Errorf("secret broker: %w", err)
		}
	}
	if action.ArtifactPublisher != nil {
		if err := ValidateCapabilityEndpoint(action.ArtifactPublisher.Endpoint, h.Config.ControlHosts); err != nil {
			return fmt.Errorf("artifact publisher: %w", err)
		}
	}
	return nil
}

func (h *Handler) LockGPUs(count int64) ([]string, func(), error) {
	return AcquireGPUs(h.Config.GPULockDirectory, count, h.Config.GPUCount)
}

type imageEnsurer interface {
	EnsureImage(ctx context.Context, image string, pull bool) error
}

func (h *Handler) EnsureImage(ctx context.Context, sandbox contracts.ActionSandbox, pull bool) error {
	ensurer, ok := h.Runner.(imageEnsurer)
	if sandbox.Runtime != SandboxOCI || !ok {
		return nil
	}
	return ensurer.EnsureImage(ctx, sandbox.OCIImage, pull)
}

func (h *Handler) Resolve(ctx context.Context, action contracts.ActionExecution, requireSignature bool) (string, error) {
	if action.RegistryArtifact == nil {
		return "", errors.New("run seats require a Registry artifact")
	}
	return h.cache.ensure(ctx, action, requireSignature && h.cache.requirePublisherSignature)
}

func (h *Handler) ExecutionTimeout(action contracts.ActionExecution) time.Duration {
	timeout := time.Duration(action.TimeoutSeconds) * time.Second
	if timeout <= 0 || timeout > h.Config.MaximumTimeout {
		return h.Config.MaximumTimeout
	}
	return timeout
}

func permissionAllowed(allowed []string, required string) bool {
	if len(allowed) == 0 {
		return false
	}
	if slices.Contains(allowed, required) || slices.Contains(allowed, "*") {
		return true
	}
	category, _, _ := strings.Cut(required, ":")
	return slices.Contains(allowed, category+":*")
}

type BoundedBuffer struct {
	buffer   bytes.Buffer
	limit    int64
	overflow bool
}

func NewBoundedBuffer(limit int64) *BoundedBuffer { return &BoundedBuffer{limit: limit} }

func (b *BoundedBuffer) Write(value []byte) (int, error) {
	originalLength := len(value)
	remaining := b.limit - int64(b.buffer.Len())
	if remaining <= 0 {
		b.overflow = true
		return originalLength, nil
	}
	if int64(len(value)) > remaining {
		value = value[:remaining]
		b.overflow = true
	}
	_, _ = b.buffer.Write(value)
	return originalLength, nil
}

func (b *BoundedBuffer) Bytes() []byte    { return b.buffer.Bytes() }
func (b *BoundedBuffer) Len() int         { return b.buffer.Len() }
func (b *BoundedBuffer) String() string   { return b.buffer.String() }
func (b *BoundedBuffer) Overflowed() bool { return b.overflow }

func (h *Handler) VerifySlotSignature(slot runseat.SlotAction) error {
	digest, err := NormalizedSHA256(slot.ArtifactSHA256)
	if err != nil {
		return err
	}
	required := !h.Config.ActionRuntimeUnsigned && h.cache.requirePublisherSignature
	return verifyKeylessSignature(digest, slot.PublisherSignature, required, h.cache.trustedPublisherKeys)
}

func DecodeSeat(spec domain.Spec) (runseat.Seat, error) {
	var seat runseat.Seat
	if err := json.Unmarshal(spec.Payload, &seat); err != nil {
		return seat, fmt.Errorf("decode run seat: %w", err)
	}
	return seat, nil
}

func TruncateDetail(detail string) string {
	if len(detail) > 1024 {
		return detail[:1024]
	}
	return detail
}

type WorkspaceServer interface {
	Mount(kindPath, id string, expiresAt time.Time, handler roomworkloads.MountHandler) (string, string, func(), error)
}

const SeatInboxInterval = 250 * time.Millisecond
