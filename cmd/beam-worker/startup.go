package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/evidence"
	"github.com/Beam-Network/beam/internal/localauth"
	"github.com/Beam-Network/beam/internal/registryauth"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/resources/measure"
	"github.com/Beam-Network/beam/internal/worker/gpulock"
	"github.com/Beam-Network/beam/internal/worker/node"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/modelcache"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
	roomsplane "github.com/Beam-Network/beam/internal/worker/planes/rooms"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	roommediahandler "github.com/Beam-Network/beam/internal/workload/handlers/roommedia"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type workerRuntime struct {
	flags *workerFlags

	controlToken     string
	capacity         domain.Resources
	declaredCapacity *domain.DeclaredCapacity
	actionMaxPids    int64
	nodePrivateKey   ed25519.PrivateKey
	identity         domain.Identity
	controlListener  net.Listener
	controlAddress   string

	capabilities []string

	mediaConfig  mediaplane.Config
	governor     *resources.Governor
	registryAuth *registryauth.Store
	host         *planeHost

	transfer *transferPlane

	tunnelsMode string
	compute     *computePlane
	media       *mediaPlane
	rooms       *roomsPlane

	planes *node.Planes

	startup  startupPlanes
	operator *planeOperator

	circuitService  *circuit.Service
	store           *runtime.FileStore
	engine          *runtime.Engine
	workerServer    *server.Server
	usageSampler    *measure.Sampler
	relayBinder     wcp.StorageProbeRelayBinder
	receipts        *evidence.Recorder
	circuitEndpoint string
}

func (rt *workerRuntime) circuits() *circuit.Service { return rt.circuitService }

func startWorker(f *workerFlags) *workerRuntime {
	rt := &workerRuntime{flags: f}
	rt.resolveControlToken()
	rt.declareResources()
	rt.loadIdentity()
	rt.listenControl()
	rt.assembleCapabilities()
	rt.newGovernor()
	registryAuthInline := rt.loadRegistryAuth()
	rt.host = rt.newPlaneHost(registryAuthInline)
	return rt
}

func (rt *workerRuntime) resolveControlToken() {
	f := rt.flags
	controlTokenPath := filepath.Join(filepath.Dir(f.statePath), "control-token")
	controlToken, err := localauth.ResolveToken(f.token, controlTokenPath)
	if err != nil {
		log.Fatal(err)
	}
	if strings.TrimSpace(f.token) == "" {
		log.Printf("local control API token: %s", controlTokenPath)
	}
	rt.controlToken = controlToken
}

func (rt *workerRuntime) declareResources() {
	f := rt.flags
	if f.mediaUDPPortMin > 65535 || f.mediaUDPPortMax > 65535 {
		log.Fatal("media UDP ports must be between 1 and 65535")
	}
	gpuAuto, parsedGPUCount, err := parseGPUCount(f.gpuCountValue)
	if err != nil {
		log.Fatal(err)
	}
	f.gpuCount = parsedGPUCount
	if f.cpuMillis < 0 || f.memory < 0 || f.scratch < 0 || f.gpuVRAM < 0 {
		log.Fatal("capacity flags cannot be negative")
	}

	fixedCapacity := domain.Resources{BandwidthMbps: f.bandwidth, Connections: 1024, Streams: 1024}
	capacity, declaredCapacity := declareCapacity(f.set, f.capacityDetection, contains(splitList(f.capabilityList), runseat.Capability),
		f.actionScratch, measure.ResolveEngine(f.actionOCIBinary),
		capacityFlags{cpuMillis: &f.cpuMillis, memoryBytes: &f.memory, scratchBytes: &f.scratch, gpuCount: &f.gpuCount,
			gpuAuto: gpuAuto, gpuVRAMBytes: &f.gpuVRAM, gpuModel: &f.gpuModel, mediaGPUs: mediaGPUs(f)}, fixedCapacity)
	if capacity.GPUCount > 0 && (capacity.GPUModel == "" || capacity.GPUVRAMBytes <= 0) {
		log.Fatal("declared GPUs need --gpu-model and --gpu-vram-bytes (or nvidia-smi to fill them in)")
	}
	f.gpuCount, f.gpuModel, f.gpuVRAM = capacity.GPUCount, capacity.GPUModel, capacity.GPUVRAMBytes
	rt.capacity, rt.declaredCapacity = capacity, declaredCapacity
	if contains(splitList(f.capabilityList), runseat.Capability) {
		f.serveModelCacheBytes = modelCacheBudget(f.set, f.actionScratch, f.serveModelCacheBytes, capacity.ScratchBytes)
	}
	rt.actionMaxPids = computehost.ParseSandboxMaxPids("--action-max-pids", f.actionMaxPidsValue, log.Printf)
	if f.gpuCount > 0 && !computehost.GPUSupported {
		log.Fatal("declared GPUs need a Unix Worker")
	}
	if f.gpuCount > 0 && !filepath.IsAbs(f.gpuLockDir) {
		log.Fatal("--gpu-lock-dir must be an absolute path, the same for every GPU Worker of the host")
	}
	if visible := gpulock.VisibleDevicesWarning(); f.gpuCount > 0 && visible != "" {
		log.Printf("WARNING: %s", visible)
	}
}

func modelCacheBudget(flags *flag.FlagSet, scratchRoot string, configured, declaredScratch int64) int64 {
	set := false
	flags.Visit(func(defined *flag.Flag) { set = set || defined.Name == "serve-model-cache-bytes" })
	if value := strings.TrimSpace(os.Getenv("BEAM_SERVE_MODEL_CACHE_BYTES")); value != "" {
		if _, err := strconv.Atoi(value); err == nil {
			set = true
		}
	}
	if set {
		return configured
	}
	free, size, err := measure.FilesystemSpace(scratchRoot)
	if err != nil {
		log.Printf("model cache: no budget, the action scratch filesystem is not read (%v): set --serve-model-cache-bytes", err)
		return 0
	}
	cached := modelcache.New(filepath.Join(scratchRoot, "serve-models"), 0, nil).Usage()
	budget := modelcache.DefaultBudget(size, free, cached, declaredScratch)
	log.Printf("model cache: budget %d bytes (%d MiB): %d MiB free on the action scratch filesystem of %d MiB, %d MiB cached, %d MiB declared scratch",
		budget, budget>>20, free>>20, size>>20, cached>>20, declaredScratch>>20)
	return budget
}

func (rt *workerRuntime) loadIdentity() {
	f := rt.flags
	if f.wcpAddress != "" || f.circuitAddress != "" {
		nodePrivateKey, err := wcp.LoadOrCreateNodeKey(f.nodeKeyPath)
		if err != nil {
			log.Fatal(err)
		}
		rt.nodePrivateKey = nodePrivateKey
		derivedNodeID := wcp.NodeID(nodePrivateKey.Public().(ed25519.PublicKey))
		if f.nodeID == "" {
			f.nodeID = derivedNodeID
		}
	}
	identity := domain.Identity{WorkerID: f.workerID, OrchestratorID: f.orchestratorID, NodeID: f.nodeID, InstanceID: fmt.Sprintf("instance_%d", time.Now().UnixNano())}
	if err := identity.Validate(); err != nil {
		log.Fatal(err)
	}
	rt.identity = identity
}

func (rt *workerRuntime) listenControl() {
	controlListener, err := net.Listen("tcp", rt.flags.addr)
	if err != nil {
		log.Fatal(err)
	}
	rt.controlListener = controlListener
	rt.controlAddress = controlListener.Addr().String()
}

func (rt *workerRuntime) assembleCapabilities() {
	f := rt.flags
	capabilities := splitList(f.capabilityList)

	rt.mediaConfig = mediaPlaneConfig(f, contains(capabilities, contracts.RoomMediaWebRTCCapability))
	if err := rt.mediaConfig.Check(); err != nil {
		log.Fatal(err)
	}

	gpuContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	warnings, err := rt.mediaConfig.CheckGPUs(gpuContext)
	cancel()
	if err != nil {
		log.Fatal(err)
	}
	for _, warning := range warnings {
		log.Printf("WARNING: %s", warning)
	}
	for _, capability := range rt.mediaConfig.RoleCapabilities() {
		if !contains(capabilities, capability) {
			capabilities = append(capabilities, capability)
		}
	}
	if contains(capabilities, runseat.Capability) && !contains(capabilities, runseat.StreamsCapability) {

		capabilities = append(capabilities, runseat.StreamsCapability)
	}
	if contains(capabilities, runseat.ServeCapability) && contains(capabilities, runseat.StreamsCapability) &&
		!contains(capabilities, runseat.ServeHeadCapability) {

		capabilities = append(capabilities, runseat.ServeHeadCapability)
	}
	if contains(capabilities, runseat.Capability) && (f.circuitAddress != "" || f.wcpAddress != "") && !contains(capabilities, runseat.CircuitReverseCapability) {

		capabilities = append(capabilities, runseat.CircuitReverseCapability, runseat.CircuitRelayCapability, runseat.CircuitCrossCapability)
	}
	if contains(capabilities, runseat.ServeCapability) && !contains(capabilities, runseat.ServeGrantCapability) {

		capabilities = append(capabilities, runseat.ServeGrantCapability)
	}
	if contains(capabilities, runseat.Capability) && !contains(capabilities, runseat.ModelsGrantCapability) {

		capabilities = append(capabilities, runseat.ModelsGrantCapability)
	}
	if contains(capabilities, runseat.ServeHeadCapability) && !contains(capabilities, runseat.ServeCapability) {
		log.Fatal("run.serve.head comes with run.serve")
	}
	if contains(capabilities, runseat.ModelsGrantCapability) && !contains(capabilities, runseat.Capability) {
		log.Fatal("run.models.grant comes with run.seat")
	}
	if contains(capabilities, runseat.ServeGrantCapability) && !contains(capabilities, runseat.ServeCapability) {
		log.Fatal("run.serve.grant comes with run.serve")
	}
	if contains(capabilities, runseat.Capability) && f.computeListener().configured() && !contains(capabilities, runseat.RelayCapability) {

		capabilities = append(capabilities, runseat.RelayCapability)
	}
	rt.capabilities = capabilities
}

func (rt *workerRuntime) newGovernor() {
	governor, err := resources.NewGovernor(rt.capacity)
	if err != nil {
		log.Fatal(err)
	}
	rt.governor = governor
}

func (rt *workerRuntime) loadRegistryAuth() string {
	f := rt.flags

	if f.actionRegistryAuthFile != "" {
		if absolute, absErr := filepath.Abs(f.actionRegistryAuthFile); absErr == nil {
			f.actionRegistryAuthFile = absolute
		}
	}

	registryAuthInline := os.Getenv(registryauth.Environment)
	_ = os.Unsetenv(registryauth.Environment)
	registryAuth, err := registryauth.Load(f.actionRegistryAuthFile, registryAuthInline)
	if err != nil {
		log.Fatal(err)
	}
	if hosts := registryAuth.Hosts(); len(hosts) > 0 {
		log.Printf("registry credentials for image pulls: %s", strings.Join(hosts, ", "))
	}
	rt.registryAuth = registryAuth
	return registryAuthInline
}

type planeHost struct {
	registry *runtime.Registry

	processMode   bool
	processConfig subsystem.Config
	closers       []func() error

	planes []node.PlaneSpec
}

func (rt *workerRuntime) newPlaneHost(registryAuthInline string) *planeHost {
	f := rt.flags
	registry := runtime.NewRegistry()
	processConfig := subsystem.Config{
		ActionCache: f.actionCache, ActionScratch: f.actionScratch,
		ActionRegistryAuthFile: f.actionRegistryAuthFile, RegistryAuthInline: registryAuthInline,
		ActionOCIBinary: f.actionOCIBinary, ActionWasmtime: f.actionWasmtime,
		ActionPermissions: splitList(f.actionPermissions), ActionRegistryHosts: splitList(f.actionRegistryHosts),
		ActionControlHosts: splitList(f.actionControlHosts), ActionPublisherKeys: splitList(f.actionPublisherKeys),
		RequirePublisherSignature: f.actionPublisherSignature,
		AllowPublicListeners:      f.allowPublicNetwork, ControlAddress: rt.controlAddress, ControlToken: rt.controlToken,
		MediaListenAddress: f.mediaAddr, MediaAdvertiseURL: f.mediaAdvertiseURL, MediaPublicIP: f.mediaPublicIP,
		MediaUDPPortMin: uint16(f.mediaUDPPortMin), MediaUDPPortMax: uint16(f.mediaUDPPortMax),
		MediaICEServers: splitList(f.mediaICEServers), MediaTURNSecret: f.mediaTURNSecret,
		MediaTURNCredentialTTL: f.mediaTURNCredentialTTL, MediaTURNUsernamePrefix: f.mediaTURNUsernamePrefix,
		MediaMaxViewers:        f.mediaMaxViewers,
		MediaWebRTCEnabled:     contains(rt.capabilities, contracts.RoomMediaWebRTCCapability),
		ActionGPUCount:         f.gpuCount,
		ActionGPULockDirectory: f.gpuLockDir,
		ActionMaxPids:          rt.actionMaxPids,
		ActionMaximumTimeout:   f.actionMaxTimeout,
		ActionRuntimeUnsigned:  f.actionRuntimeUnsigned,
		ServeSeats:             contains(rt.capabilities, runseat.ServeCapability),
		ServeModelCacheBytes:   f.serveModelCacheBytes,
		ServePrefetch:          f.servePrefetch,

		ServePrefetchBytesPerSecond: f.servePrefetchMbps * 1_000_000 / 8,
	}
	if f.subsystemMode != "process" && f.subsystemMode != "integrated" {
		log.Fatal("--subsystem-mode must be process or integrated")
	}
	for name, mode := range map[string]string{"--media-plane": f.mediaPlane, "--transfer-plane": f.transferPlane, "--tunnels-plane": f.tunnelsPlane} {
		if mode != "process" && mode != "integrated" {
			log.Fatalf("%s must be process or integrated", name)
		}
	}
	return &planeHost{registry: registry, processMode: f.subsystemMode == "process", processConfig: processConfig}
}

func (h *planeHost) isolate(handler runtime.Handler) {
	if h.processMode {
		isolated, isolateErr := subsystem.NewProcessHandler(handler, h.processConfig)
		if isolateErr != nil {
			log.Fatal(isolateErr)
		}
		handler = isolated
	}
	h.register(handler)
}

func (h *planeHost) register(handler runtime.Handler) {
	if registerErr := h.registry.Register(handler); registerErr != nil {
		log.Fatal(registerErr)
	}
}

func (h *planeHost) addPlane(spec node.PlaneSpec) { h.planes = append(h.planes, spec) }

func (h *planeHost) onClose(closer func() error) { h.closers = append(h.closers, closer) }

func (h *planeHost) close() {
	for index := len(h.closers) - 1; index >= 0; index-- {
		_ = h.closers[index]()
	}
}

func validateRoomMediaStartup(capabilities []string, advertiseURL string) error {
	if !contains(capabilities, contracts.RoomMediaWebRTCCapability) {
		return nil
	}
	if !contains(capabilities, "room.media") {
		return errors.New("room.media.webrtc.v1 requires room.media")
	}
	if err := roommediahandler.ValidateAdvertiseURL(advertiseURL); err != nil {
		return fmt.Errorf("room.media.webrtc.v1 requires media-advertise-url: %w", err)
	}
	return nil
}

func validateRoomDirectStartup(capabilities []string, listenAddress, advertiseURL string) error {
	if err := roomsplane.CheckCapabilities(capabilities); err != nil {
		return err
	}
	if contains(capabilities, runseat.WorkspaceCapability) && !contains(capabilities, runseat.Capability) {
		return errors.New("run.workspace requires run.seat")
	}
	config := roomsplane.ConfigFromCapabilities(capabilities)
	config.MessageAddress, config.MessageAdvertiseURL = listenAddress, advertiseURL
	if !config.Direct() {
		return nil
	}
	if err := roomworkloadhandlers.ValidateDirectServerConfig(roomworkloadhandlers.DirectServerConfig{
		ListenAddress: listenAddress, AdvertiseURL: advertiseURL}); err != nil {
		return fmt.Errorf("direct room messages and streams require room-message-addr and room-message-advertise-url: %w", err)
	}
	return nil
}

func validateRoomTransferStartup(advertiseURL string) error {
	return roomsplane.ValidateTransferAdvertiseURL(advertiseURL)
}

func validateAdvertisedEndpoint(endpoint string) error {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return fmt.Errorf("invalid advertised Circuit endpoint: %w", err)
	}
	if host == "" {
		return errors.New("advertised Circuit endpoint requires a reachable host")
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return errors.New("--circuit-advertise is required when Circuit listens on an unspecified address")
	}
	return nil
}
