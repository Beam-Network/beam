package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/registryauth"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type workerFlags struct {
	set *flag.FlagSet

	planeOps *planeOperatorFlags

	workerID, orchestratorID, nodeID string
	addr, token                      string

	cpuMillis, memory, scratch int64
	capacityDetection          bool
	bandwidth                  int64
	gpuCountValue              string

	gpuCount             int64
	gpuLockDir, gpuModel string
	gpuVRAM              int64

	capabilityList, environment, relayKeys, statePath string

	actionCache, actionScratch, actionPermissions            string
	actionRegistryHosts, actionControlHosts, actionOCIBinary string
	actionRegistryAuthFile, actionWasmtime                   string
	actionPublisherSignature                                 bool
	actionPublisherKeys                                      string
	actionRuntimeUnsigned                                    bool
	actionMaxTimeout                                         time.Duration
	actionMaxPidsValue                                       string
	allowPublicNetwork                                       bool

	serveModelCacheBytes int64
	servePrefetch        string
	servePrefetchMbps    int64

	mediaAddr, mediaAdvertiseURL               string
	roomTransferAddr, roomTransferAdvertiseURL string
	roomStorageAddr, roomStorageAdvertiseURL   string
	roomMessageAddr, roomMessageAdvertiseURL   string
	roomNetAddr, roomNetAdvertiseAddr          string

	roomNetPort                                   int
	publicIP                                      string
	runAddr, runAdvertiseURL                      string
	mediaPublicIP                                 string
	mediaUDPPortMin, mediaUDPPortMax              uint
	mediaICEServers, mediaTURNSecret              string
	mediaTURNCredentialTTL                        time.Duration
	mediaTURNUsernamePrefix                       string
	mediaMaxViewers                               int
	mediaPublisherReconnectGrace                  time.Duration
	wcpAddress, wcpCA, wcpServerName, nodeKeyPath string
	circuitAddress, circuitAdvertise              string
	circuitState, receiptState                    string
	subsystemMode, region, delegation             string
	mediaRoles                                    mediaRoleFlags

	mediaPlane string

	computePlane string

	transferPlane, tunnelsPlane string

	roomsPlane string
}

func parseWorkerFlags(arguments []string) *workerFlags {
	f := &workerFlags{}
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	f.set = flags
	flags.StringVar(&f.workerID, "worker-id", os.Getenv("BEAM_WORKER_ID"), "canonical BeamCore worker_id")
	flags.StringVar(&f.orchestratorID, "orchestrator-id", os.Getenv("BEAM_ORCHESTRATOR_ID"), "Orchestrator membership id")
	flags.StringVar(&f.nodeID, "node-id", os.Getenv("BEAM_NODE_ID"), "BeamLink node identity")
	flags.StringVar(&f.addr, "addr", "127.0.0.1:8780", "owner-local control listen address")
	flags.StringVar(&f.token, "control-token", os.Getenv("BEAM_WORKER_CONTROL_TOKEN"), "bearer token for the local control API; generated in the state directory when empty")
	flags.Int64Var(&f.cpuMillis, "cpu-millis", int64(envIntOrDefault("BEAM_CPU_MILLIS", 1000)), "reservable CPU in millicores; when capacity detection runs, unset takes the detected CPUs and a value above the host is clamped to it")
	flags.Int64Var(&f.memory, "memory-bytes", 512<<20, "reservable memory; when capacity detection runs, unset takes the detected memory less the reserve and a value above the host is clamped to it")
	flags.Int64Var(&f.scratch, "scratch-bytes", 10<<30, "reservable scratch bytes; when capacity detection runs, unset takes the detected scratch and a value above the filesystem's size is clamped to it")
	flags.BoolVar(&f.capacityDetection, "capacity-detection", capacityDetectionDefault(),
		"on a run.seat Worker, detect the host's capacity (memory less a 5% reserve of at least 1 GiB, scratch up to half its filesystem, CPU whole, within the Worker's own cgroup limits) and measure host and workload usage; Linux with cgroup v2 and PSI only, one detecting Worker per host, not when --cpu-millis and --memory-bytes are both set; elsewhere the capacity flags apply as they are")
	flags.Int64Var(&f.bandwidth, "bandwidth-mbps", 100, "reservable bandwidth")
	flags.StringVar(&f.gpuCountValue, "gpu-count", gpuCountDefault(), "GPUs declared for OCI actions (host devices 0..count-1): a count, checked and capped by nvidia-smi when capacity detection runs, or auto for the NVIDIA GPUs nvidia-smi lists and Docker's nvidia runtime can run; the host's GPU Workers share them through --gpu-lock-dir; media.transcode keeps off them unless --media-gpu-share")
	flags.StringVar(&f.gpuLockDir, "gpu-lock-dir", envOrDefault("BEAM_GPU_LOCK_DIR", computehost.DefaultGPULockDirectory),
		"absolute host-wide directory where the host's GPU Workers lock their GPUs (GPU seats exclusively, media.transcode sessions shared), whatever their working directories; created world-writable and sticky when missing; a containerized Worker bind-mounts the host's")
	flags.StringVar(&f.gpuModel, "gpu-model", os.Getenv("BEAM_GPU_MODEL"), "model of the declared GPUs")
	flags.Int64Var(&f.gpuVRAM, "gpu-vram-bytes", int64(envIntOrDefault("BEAM_GPU_VRAM_BYTES", 0)), "VRAM of each declared GPU in bytes")
	flags.StringVar(&f.capabilityList, "capabilities", "transfer.multipart,transfer.multipart.fanout.v1,transfer.authenticated_part.v1,transfer.source_digest.v1,room.transfer,room.transfer.direct.v1,room.transfer.e2ee.v2,room.transfer.lease_renewal.v1,room.transfer.stream_relay.v1,storage.probe.relay.v2", "comma-separated enabled capabilities")
	flags.StringVar(&f.environment, "beamcore-environment", envOrDefault("BEAM_ENV", "dev"), "BeamCore environment (dev or prod); selects the pinned storage probe relay keys")
	flags.StringVar(&f.relayKeys, "storage-probe-relay-keys", os.Getenv("BEAM_STORAGE_PROBE_RELAY_KEYS"), "optional comma-separated base64url Ed25519 keys replacing the pinned storage probe relay keys during a key rotation")
	flags.StringVar(&f.statePath, "state", "data/worker/workloads.json", "durable workload journal")
	flags.StringVar(&f.actionCache, "action-cache", "data/worker/action-cache", "content-addressed Studio action cache")
	flags.StringVar(&f.actionScratch, "action-scratch", "data/worker/action-scratch", "Studio sandbox scratch root")
	flags.StringVar(&f.actionPermissions, "action-permissions", "storage:read,storage:write", "permissions allowed for Studio actions")
	flags.StringVar(&f.actionRegistryHosts, "action-registry-hosts", os.Getenv("BEAM_ACTION_REGISTRY_HOSTS"), "comma-separated action registry, object-storage and run coordinator hosts (code downloads and seat directories)")
	flags.StringVar(&f.actionControlHosts, "action-control-hosts", os.Getenv("BEAM_ACTION_CONTROL_HOSTS"), "comma-separated secret broker and artifact publisher hosts")
	flags.StringVar(&f.actionOCIBinary, "action-oci-runtime", os.Getenv("BEAM_ACTION_OCI_RUNTIME"), "Docker or Podman binary for OCI actions")
	flags.StringVar(&f.actionRegistryAuthFile, "action-registry-auth-file", os.Getenv(registryauth.FileEnvironment),
		"operator's registry credentials file ({\"auths\":{\"ghcr.io\":{\"username\":…,\"password\":…}}}, mode 600) for pulling private digest-pinned images from the orchestrator's --action-image-pull hosts; "+registryauth.Environment+"=host=user:token also works")
	flags.StringVar(&f.actionWasmtime, "action-wasmtime", os.Getenv("BEAM_ACTION_WASMTIME"), "Wasmtime binary for WASI actions")
	flags.BoolVar(&f.actionPublisherSignature, "action-require-publisher-signature", true, "require Ed25519 signatures on downloaded action artifacts")
	flags.StringVar(&f.actionPublisherKeys, "action-publisher-keys", os.Getenv("BEAM_ACTION_PUBLISHER_KEYS"), "comma-separated trusted base64url Ed25519 action publisher keys")
	flags.BoolVar(&f.actionRuntimeUnsigned, "action-runtime-unsigned", os.Getenv("BEAM_ACTION_RUNTIME_UNSIGNED") != "false",
		"accept action runtime (AR) actions by sha256 without a publisher signature")
	flags.DurationVar(&f.actionMaxTimeout, "action-max-timeout", 0, "longest action execution; 0 keeps the handler default (5m)")
	flags.StringVar(&f.actionMaxPidsValue, "action-max-pids", os.Getenv("BEAM_ACTION_MAX_PIDS"),
		"bound of an OCI action's pids limit, 64 + 512 per GPU it holds (default 8192; under 64 is raised to 64)")
	flags.Int64Var(&f.serveModelCacheBytes, "serve-model-cache-bytes", int64(envIntOrDefault("BEAM_SERVE_MODEL_CACHE_BYTES", 0)),
		"disk budget of the Worker's weight cache (<action-scratch>/serve-models): past it, the least recently used models no seat uses are evicted; unset on Linux, the action scratch filesystem's free space and the cache's bytes, less 5% of the filesystem and the declared scratch, at least 1 GiB; 0 keeps every model, and the cache grows with each model served")
	flags.StringVar(&f.servePrefetch, "serve-prefetch", os.Getenv("BEAM_SERVE_PREFETCH"),
		"comma-separated public Hugging Face models the Worker downloads into its weight cache in the background, <org>/<name>@<revision>[:<glob>|<glob>] (the globs select the weights, default all; the small git files always come); needs a weight cache budget (--serve-model-cache-bytes not 0)")
	flags.Int64Var(&f.servePrefetchMbps, "serve-prefetch-mbps", int64(envIntOrDefault("BEAM_SERVE_PREFETCH_MBPS", 100)),
		"bandwidth bound of the weight cache's prefetch in Mbit/s; 0 is unbounded")
	flags.BoolVar(&f.allowPublicNetwork, "allow-public-network-listeners", false, "allow assignment-token-protected public tunnel and room listeners")
	flags.StringVar(&f.mediaAddr, "media-addr", envOrDefault("BEAM_MEDIA_LISTEN_ADDR", "127.0.0.1:0"), "WHIP/WHEP signaling listen address for worker-hosted room media")
	flags.StringVar(&f.mediaAdvertiseURL, "media-advertise-url", os.Getenv("BEAM_MEDIA_ADVERTISE_URL"), "public base URL reaching the worker media listener")
	flags.StringVar(&f.roomTransferAddr, "room-transfer-addr", envOrDefault("BEAM_ROOM_TRANSFER_LISTEN_ADDR", "127.0.0.1:0"), "HTTP listen address for Worker-hosted room transfers")
	flags.StringVar(&f.roomTransferAdvertiseURL, "room-transfer-advertise-url", os.Getenv("BEAM_ROOM_TRANSFER_ADVERTISE_URL"), "public base URL reaching the Worker room-transfer listener")
	flags.StringVar(&f.roomStorageAddr, "room-storage-addr", os.Getenv("BEAM_ROOM_STORAGE_LISTEN_ADDR"), "TLS listen address for worker-executed hybrid room transfers")
	flags.StringVar(&f.roomStorageAdvertiseURL, "room-storage-advertise-url", os.Getenv("BEAM_ROOM_STORAGE_ADVERTISE_URL"), "HTTPS URL reaching the hybrid room listener")
	flags.StringVar(&f.roomMessageAddr, "room-message-addr", os.Getenv("BEAM_ROOM_MESSAGE_LISTEN_ADDR"), "TLS listen address for Worker-hosted encrypted room messages and streams")
	flags.StringVar(&f.roomMessageAdvertiseURL, "room-message-advertise-url", os.Getenv("BEAM_ROOM_MESSAGE_ADVERTISE_URL"), "HTTPS URL reaching the direct room message and stream listener")
	flags.StringVar(&f.roomNetAddr, "room-net-addr", os.Getenv("BEAM_ROOM_NET_LISTEN_ADDR"), "UDP listen address of the room network QUIC listener (room.net.direct.v1 Worker relays)")
	flags.StringVar(&f.roomNetAdvertiseAddr, "room-net-advertise-addr", os.Getenv("BEAM_ROOM_NET_ADVERTISE_ADDR"), "host:port members dial to reach the room network QUIC listener ({port} expands to the bound port)")
	flags.StringVar(&f.runAddr, "run-addr", os.Getenv("BEAM_RUN_LISTEN_ADDR"), "TLS listen address of the compute plane (run lanes, serve sessions, relays, workspace legs); unset, compute shares --room-message-addr")
	flags.StringVar(&f.runAdvertiseURL, "run-advertise-url", os.Getenv("BEAM_RUN_ADVERTISE_URL"), "HTTPS URL reaching the compute plane's TLS listener (--run-addr)")
	flags.IntVar(&f.roomNetPort, "room-net-port", envIntOrDefault("BEAM_ROOM_NET_PORT", 0),
		"serve room network relays on this UDP port: enables room.net and room.net.direct.v1, listens on every address and advertises --public-ip (else --media-public-ip) with this port; --room-net-addr and --room-net-advertise-addr override")
	flags.StringVar(&f.publicIP, "public-ip", os.Getenv("BEAM_PUBLIC_IP"), "this Worker's public IP, advertised by the listeners that take it (--room-net-port)")
	flags.StringVar(&f.mediaPublicIP, "media-public-ip", os.Getenv("BEAM_MEDIA_PUBLIC_IP"), "public IP announced in worker WebRTC ICE candidates")
	flags.UintVar(&f.mediaUDPPortMin, "media-udp-port-min", uint(envIntOrDefault("BEAM_MEDIA_UDP_PORT_MIN", 0)), "minimum worker WebRTC UDP port")
	flags.UintVar(&f.mediaUDPPortMax, "media-udp-port-max", uint(envIntOrDefault("BEAM_MEDIA_UDP_PORT_MAX", 0)), "maximum worker WebRTC UDP port")
	flags.StringVar(&f.mediaICEServers, "media-ice-servers", os.Getenv("BEAM_MEDIA_ICE_SERVERS"), "comma-separated STUN/TURN URLs offered by the worker SFU")
	flags.StringVar(&f.mediaTURNSecret, "media-turn-secret", os.Getenv("BEAM_MEDIA_TURN_SECRET"), "coturn REST shared secret used for temporary room media credentials")
	flags.DurationVar(&f.mediaTURNCredentialTTL, "media-turn-credential-ttl", envDurationOrDefault("BEAM_MEDIA_TURN_CREDENTIAL_TTL", 3*time.Hour), "lifetime of temporary room media TURN credentials")
	flags.StringVar(&f.mediaTURNUsernamePrefix, "media-turn-username-prefix", envOrDefault("BEAM_MEDIA_TURN_USERNAME_PREFIX", "beam"), "prefix for temporary room media TURN usernames")
	flags.IntVar(&f.mediaMaxViewers, "media-max-viewers", envIntOrDefault("BEAM_MEDIA_MAX_VIEWERS", 64), "maximum WHEP viewers per worker media session")
	flags.DurationVar(&f.mediaPublisherReconnectGrace, "media-publisher-reconnect-grace", envDurationOrDefault("BEAM_MEDIA_PUBLISHER_RECONNECT_GRACE", 30*time.Second), "time a room media flow remains active while its publisher reconnects")
	flags.StringVar(&f.wcpAddress, "wcp-address", os.Getenv("BEAM_WCP_ADDRESS"), "Orchestrator WCP host:port; empty disables WCP")
	flags.StringVar(&f.wcpCA, "wcp-ca", os.Getenv("BEAM_WCP_CA"), "Orchestrator WCP certificate authority")
	flags.StringVar(&f.wcpServerName, "wcp-server-name", os.Getenv("BEAM_WCP_SERVER_NAME"), "Orchestrator TLS server name")
	flags.StringVar(&f.nodeKeyPath, "node-key", "data/worker/node.key", "Ed25519 WCP node key")
	flags.StringVar(&f.circuitAddress, "circuit-addr", os.Getenv("BEAM_CIRCUIT_LISTEN_ADDR"), "direct Worker-to-Worker TLS listen address; empty disables Circuits")
	flags.StringVar(&f.circuitAdvertise, "circuit-advertise", os.Getenv("BEAM_CIRCUIT_ADVERTISE"), "reachable host:port announced to the Orchestrator; defaults to the bound address")
	flags.StringVar(&f.circuitState, "circuit-state", "data/worker/circuits.json", "durable data-plane circuit table")
	flags.StringVar(&f.receiptState, "receipt-state", "data/worker/receipts.json", "durable signed receipt journal")
	flags.StringVar(&f.subsystemMode, "subsystem-mode", envOrDefault("BEAM_WORKER_SUBSYSTEM_MODE", "process"), "handler isolation mode: process or integrated")
	flags.StringVar(&f.mediaPlane, "media-plane", envOrDefault("BEAM_MEDIA_PLANE", "process"),
		"where Worker-hosted media (room.media.webrtc.v1, media roles) runs: process, a media plane subprocess the Worker supervises and restarts (a crash withdraws the media capabilities until it is back), or integrated, in the Worker process as before")
	flags.StringVar(&f.computePlane, "compute-plane", os.Getenv("BEAM_COMPUTE_PLANE"),
		"where run seats run (run.seat with run.signal, run.streams, run.serve, run.workspace, run.relay, the compute listener and the GPU gate): process, a compute plane subprocess the Worker supervises and restarts (a crash withdraws the run capabilities until it is back; seats resume as after a Worker restart), which needs --run-addr or no compute listener (a serve relay), or integrated, in the Worker process as before; unset: process unless compute shares --room-message-addr")
	flags.StringVar(&f.transferPlane, "transfer-plane", envOrDefault("BEAM_TRANSFER_PLANE", "process"),
		"where the transfer plane (transfer.multipart, transfer.source_digest.v1, transfer.distribute, storage.probe.relay.v2) runs: process, a transfer plane subprocess the Worker supervises and restarts (a crash withdraws the transfer capabilities until it is back), or integrated, in the Worker process as before")
	flags.StringVar(&f.tunnelsPlane, "tunnels-plane", envOrDefault("BEAM_TUNNELS_PLANE", "process"),
		"where the tunnels plane (tunnel.http, tunnel.tcp) runs: process, a tunnels plane subprocess the Worker supervises and restarts, or integrated, in the Worker process as before")
	flags.StringVar(&f.roomsPlane, "rooms-plane", os.Getenv("BEAM_ROOMS_PLANE"),
		"where room workloads (room.transfer, room.message, room.stream, room.net, room.datagram, room.command) run: process, a rooms plane subprocess the Worker supervises and restarts (a crash withdraws the room capabilities until it is back; it needs compute off the rooms direct listener: --run-addr, or no run.seat with --room-message-addr), or integrated, in the Worker process as before; unset: process when allowed, else integrated")
	flags.StringVar(&f.region, "region", os.Getenv("BEAM_REGION"),
		"Worker region label; a broad region code (wnam, enam, sam, weur, eeur, apac, oc, afr, me) also places room network relays near their members, unless the Worker has media roles (--media-roles), whose --media-region claim then places them")
	flags.StringVar(&f.delegation, "orchestrator-delegation", os.Getenv("BEAM_ORCHESTRATOR_DELEGATION"), "base64url Orchestrator delegation")

	f.mediaRoles = registerMediaRoleFlags(flags)
	f.planeOps = registerPlaneOperatorFlags(flags)
	_ = flags.Parse(arguments)
	if err := f.applyRoomNetwork(); err != nil {
		log.Fatal(err)
	}

	if f.mediaPublisherReconnectGrace > 30*time.Second {
		log.Printf("--media-publisher-reconnect-grace %s is above the spec's 30s: clamped to 30s", f.mediaPublisherReconnectGrace)
		f.mediaPublisherReconnectGrace = 30 * time.Second
	}
	return f
}

func (f *workerFlags) applyRoomNetwork() error {
	if raw := strings.TrimSpace(os.Getenv("BEAM_ROOM_NET_PORT")); f.roomNetPort == 0 && raw != "" && raw != "0" {
		return fmt.Errorf("BEAM_ROOM_NET_PORT=%q is not a UDP port", raw)
	}
	if f.roomNetPort < 0 || f.roomNetPort > 65535 {
		return fmt.Errorf("--room-net-port %d is not a UDP port (1-65535)", f.roomNetPort)
	}
	capabilities := splitList(f.capabilityList)
	if f.roomNetPort > 0 {
		port := strconv.Itoa(f.roomNetPort)
		advertisePort := port
		if f.roomNetAddr == "" {
			f.roomNetAddr = ":" + port
		} else {
			advertisePort = "{port}"
		}
		if host := firstNonEmptyString(f.publicIP, f.mediaPublicIP); f.roomNetAdvertiseAddr == "" && host != "" {
			f.roomNetAdvertiseAddr = net.JoinHostPort(host, advertisePort)
		}
	}
	if f.roomNetPort > 0 || contains(capabilities, string(domain.KindRoomNet)) || contains(capabilities, contracts.RoomNetDirectCapability) {
		for _, capability := range []string{string(domain.KindRoomNet), contracts.RoomNetDirectCapability} {
			if !contains(capabilities, capability) {
				capabilities = append(capabilities, capability)
			}
		}
	}
	f.capabilityList = strings.Join(capabilities, ",")
	return nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
