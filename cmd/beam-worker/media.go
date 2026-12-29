package main

import (
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Beam-Network/beam/internal/worker/mediafleet"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
)

type mediaRoleFlags struct {
	roles              *string
	region             *string
	egressMbps         *int64
	ingressMbps        *int64
	selfTest           *bool
	selfTestURL        *string
	httpsAddr          *string
	rtmpPort           *int
	rtmpsPort          *int
	srtPort            *int
	cacheDir           *string
	cacheBytes         *int64
	cacheMemoryBytes   *int64
	gpuEncoderSessions *int
	gpus               *string
	gpuShare           *bool
	edgeDomain         *string
	probeTrustedCIDRs  *string
	checkpointS        *int
}

func registerMediaRoleFlags(flags *flag.FlagSet) mediaRoleFlags {
	return mediaRoleFlags{
		roles: flags.String("media-roles", os.Getenv("BEAM_MEDIA_ROLES"),
			"comma-separated media roles this Worker serves: media.sfu, media.relay, media.ingest, media.transcode, media.package, media.shield, media.edge (empty: none)"),
		region: flags.String("media-region", os.Getenv("BEAM_MEDIA_REGION"),
			"media region claim, a broad region: wnam, enam, sam, weur, eeur, apac, oc, afr, me (Core verifies it by RTT)"),
		egressMbps:  flags.Int64("media-egress-mbps", envInt64("BEAM_MEDIA_EGRESS_MBPS", 0), "declared media egress bandwidth in Mbit/s"),
		ingressMbps: flags.Int64("media-ingress-mbps", envInt64("BEAM_MEDIA_INGRESS_MBPS", 0), "declared media ingress bandwidth in Mbit/s (required with media.ingest)"),
		selfTest: flags.Bool("media-self-test", os.Getenv("BEAM_MEDIA_SELF_TEST") != "false",
			"measure media bandwidth at start and every 6 h and report it beside the declared values"),
		selfTestURL: flags.String("media-self-test-url", os.Getenv("BEAM_MEDIA_SELF_TEST_URL"),
			"speed test server of the bandwidth self test, with the Cloudflare speed test API (POST /__up, GET /__down?bytes=N); empty: no self test, only the declared bandwidth is reported"),
		httpsAddr: flags.String("media-https-addr", envOrDefault("BEAM_MEDIA_HTTPS_ADDR", ":443"),
			"browser-facing HTTPS listener of media nodes (edge host certificate)"),
		rtmpPort:  flags.Int("media-rtmp-port", envIntOrDefault("BEAM_MEDIA_RTMP_PORT", 1935), "RTMP ingest port (media.ingest)"),
		rtmpsPort: flags.Int("media-rtmps-port", envIntOrDefault("BEAM_MEDIA_RTMPS_PORT", 1936), "RTMPS ingest port (media.ingest)"),
		srtPort:   flags.Int("media-srt-port", envIntOrDefault("BEAM_MEDIA_SRT_PORT", 9000), "SRT ingest UDP port (media.ingest)"),
		cacheDir:  flags.String("media-cache-dir", os.Getenv("BEAM_MEDIA_CACHE_DIR"), "disk directory of the media.shield and media.edge cache and of the media.package DVR store (required for those roles)"),
		cacheBytes: flags.Int64("media-cache-bytes", envInt64("BEAM_MEDIA_CACHE_BYTES", 0),
			"disk cache size in bytes of media.shield and media.edge"),
		cacheMemoryBytes: flags.Int64("media-cache-memory-bytes", envInt64("BEAM_MEDIA_CACHE_MEMORY_BYTES", 0),
			"memory cache size in bytes of media.shield and media.edge"),
		gpuEncoderSessions: flags.Int("media-gpu-encoder-sessions", envIntOrDefault("BEAM_MEDIA_GPU_ENCODER_SESSIONS", -1),
			"NVENC sessions offered to media.transcode (-1: detected with nvidia-smi; 0: no GPU encoding, the Worker serves source and audio-only ladders only)"),
		gpus: flags.String("media-gpus", envOrDefault("BEAM_MEDIA_GPUS", "auto"),
			"NVIDIA GPUs media.transcode encodes on: auto (the NVENC GPUs nvidia-smi lists that are not seat GPUs, devices 0..--gpu-count-1), none, or a comma list of nvidia-smi indexes, which must not be seat GPUs unless --media-gpu-share; --gpu-count auto stops before the first one listed"),
		gpuShare: flags.Bool("media-gpu-share", os.Getenv("BEAM_MEDIA_GPU_SHARE") == "true",
			"let media.transcode encode on seat GPUs too: both planes report them and the GPU locks in --gpu-lock-dir decide at run time (a device is one GPU seat's or the transcoders', never both at once)"),
		edgeDomain: flags.String("media-edge-domain", os.Getenv("BEAM_MEDIA_EDGE_DOMAIN"),
			"local and development override of the edge domain: Core sends the network's domain in its capacity acknowledgement and wins; this Worker's edge host is <label>.edge.<domain>"),
		checkpointS: flags.Int("media-recording-checkpoint-s", envIntOrDefault("BEAM_MEDIA_RECORDING_CHECKPOINT_S", mediafleet.RecordingCheckpointDefaultS),
			"checkpoint interval in seconds of a recording generation (media.package), 60-3600: playlists, manifest pages and recording.json are rewritten so a crashed packager's recording stays playable"),
		probeTrustedCIDRs: flags.String("media-probe-trusted-cidrs", os.Getenv("BEAM_MEDIA_PROBE_TRUSTED_CIDRS"),
			"comma-separated CIDRs or addresses of BeamCore's bandwidth probe sources (published by the network); they get a reserved probe slot and budget"),
	}
}

func mediaPlaneConfig(f *workerFlags, webrtc bool) mediaplane.Config {
	roles := f.mediaRoles
	return mediaplane.Config{WorkerID: f.workerID, StateDir: filepath.Dir(f.statePath), WebRTC: webrtc,
		ListenAddress: f.mediaAddr, AdvertiseURL: f.mediaAdvertiseURL, PublicIP: f.mediaPublicIP,
		UDPPortMin: uint16(f.mediaUDPPortMin), UDPPortMax: uint16(f.mediaUDPPortMax), ICEServers: splitList(f.mediaICEServers),
		TURNSecret: f.mediaTURNSecret, TURNCredentialTTL: f.mediaTURNCredentialTTL, TURNUsernamePrefix: f.mediaTURNUsernamePrefix,
		MaxViewers: f.mediaMaxViewers, PublisherReconnectGrace: f.mediaPublisherReconnectGrace,
		AllowPublicListeners: f.allowPublicNetwork, LegacyProcess: f.subsystemMode == "process",
		Roles: mediaplane.Roles{Roles: *roles.roles, Region: *roles.region, EgressMbps: *roles.egressMbps,
			IngressMbps: *roles.ingressMbps, SelfTest: *roles.selfTest, SelfTestURL: *roles.selfTestURL,
			HTTPSAddr: *roles.httpsAddr, RTMPPort: *roles.rtmpPort, RTMPSPort: *roles.rtmpsPort, SRTPort: *roles.srtPort,
			CacheDir: *roles.cacheDir, CacheBytes: *roles.cacheBytes, CacheMemoryBytes: *roles.cacheMemoryBytes,
			GPUEncoderSessions: *roles.gpuEncoderSessions, GPUs: *roles.gpus, GPUShare: *roles.gpuShare, EdgeDomain: *roles.edgeDomain,
			ProbeTrustedCIDRs: *roles.probeTrustedCIDRs, RecordingCheckpointS: *roles.checkpointS},
		SeatGPUs: f.gpuCount, GPULockDirectory: f.gpuLockDir}
}

func mediaGPUs(f *workerFlags) []int {
	roles, err := mediafleet.ParseRoles(*f.mediaRoles.roles)
	if err != nil || len(roles) == 0 || *f.mediaRoles.gpuShare {
		return nil
	}
	selection, err := mediafleet.ParseGPUs(*f.mediaRoles.gpus)
	if err != nil {
		return nil
	}
	return selection.Devices
}

func envInt64(name string, fallback int64) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(name)), 10, 64)
	if err != nil {
		return fallback
	}
	return value
}
