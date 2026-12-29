package mediafleet

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/worker/gpulock/gpulocktest"
)

func transcodeWorker() Config {
	return Config{WorkerID: "worker-1", Roles: []string{"media.transcode"}, Region: "enam", EgressMbps: 1000,
		PublicIP: "203.0.113.7", HTTPSAddr: ":443", GPUEncoderSessions: -1, GPUs: GPUSelection{Auto: true}}
}

var fourL4 = []DetectedGPU{{0, "NVIDIA L4"}, {1, "NVIDIA L4"}, {2, "NVIDIA L4"}, {3, "NVIDIA L4"}}

func indexes(gpu *GPUInfo) []int {
	if gpu == nil {
		return nil
	}
	var devices []int
	for _, device := range gpu.Devices {
		devices = append(devices, device.Index)
	}
	return devices
}

func TestTranscoderGPUsSplitFromSeatGPUs(t *testing.T) {
	config := transcodeWorker()
	config.SeatGPUs = 2
	gpu, note, err := resolveGPU(config, fourL4, true)
	if err != nil || note != "" {
		t.Fatalf("split: %v, %q", err, note)
	}
	if got := indexes(gpu); len(got) != 2 || got[0] != 2 || got[1] != 3 || gpu.MaxEncoderSessions != 2*professionalNVENCSessions {
		t.Fatalf("split: devices %v, %d sessions; want GPUs 2,3 with 32 sessions", got, gpu.MaxEncoderSessions)
	}

	config.GPUShare = true
	gpu, _, err = resolveGPU(config, fourL4, true)
	if err != nil || len(indexes(gpu)) != 4 {
		t.Fatalf("shared: devices %v, %v; want every GPU", indexes(gpu), err)
	}

	config.GPUShare, config.SeatGPUs = false, 4
	gpu, note, err = resolveGPU(config, fourL4, true)
	if err != nil || gpu != nil || !strings.Contains(note, "every NVENC GPU is a seat GPU") {
		t.Fatalf("all GPUs to seats: %v, %v, %q; want no transcoder GPU, said once", gpu, err, note)
	}

	config.SeatGPUs = 0
	config.GPUs = GPUSelection{Devices: []int{1, 3}}
	gpu, _, err = resolveGPU(config, fourL4, true)
	if got := indexes(gpu); err != nil || len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("explicit: %v, %v", got, err)
	}
	config.GPUs = GPUSelection{None: true}
	if gpu, _, err := resolveGPU(config, fourL4, true); gpu != nil || err != nil {
		t.Fatalf("none: %v, %v", gpu, err)
	}
}

func TestTranscoderGPUsFailClosed(t *testing.T) {
	config := transcodeWorker()
	config.SeatGPUs = 2
	config.GPUs = GPUSelection{Devices: []int{1, 2}}
	if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "--media-gpus 1 overlaps the seat GPUs 0..1") {
		t.Fatalf("overlap: %v", err)
	}
	config.GPUShare = true
	if err := config.Validate(); err != nil {
		t.Fatalf("overlap with --media-gpu-share: %v", err)
	}

	config = transcodeWorker()
	config.GPUs = GPUSelection{Devices: []int{5}}
	if _, _, err := resolveGPU(config, fourL4, true); err == nil || !strings.Contains(err.Error(), "GPU 5, which nvidia-smi does not list") {
		t.Fatalf("unlisted device: %v", err)
	}
	if _, _, err := resolveGPU(config, nil, false); err == nil || !strings.Contains(err.Error(), "nvidia-smi is unavailable") {
		t.Fatalf("a list without nvidia-smi: %v", err)
	}
	config.GPUs = GPUSelection{Devices: []int{0}}
	if _, _, err := resolveGPU(config, []DetectedGPU{{0, "NVIDIA A100-SXM4-40GB"}}, true); err == nil || !strings.Contains(err.Error(), "no NVENC") {
		t.Fatalf("a device without NVENC: %v", err)
	}

	config = transcodeWorker()
	config.GPUEncoderSessions, config.SeatGPUs = 8, 1
	if _, _, err := resolveGPU(config, nil, false); err == nil || !strings.Contains(err.Error(), "needs nvidia-smi") {
		t.Fatalf("declared sessions beside seat GPUs without nvidia-smi: %v", err)
	}
	config.SeatGPUs = 0
	gpu, _, err := resolveGPU(config, nil, false)
	if err != nil || gpu == nil || gpu.Devices != nil || gpu.MaxEncoderSessions != 8 {
		t.Fatalf("declared sessions without nvidia-smi or seat GPUs: %+v, %v; want every GPU, as before", gpu, err)
	}

	config = transcodeWorker()
	config.GPULockDirectory = "relative/locks"
	if err := config.Validate(); err == nil || !strings.Contains(err.Error(), "--gpu-lock-dir must be an absolute path") {
		t.Fatalf("relative lock directory: %v", err)
	}
}

func TestTranscoderGPUSessions(t *testing.T) {
	config := transcodeWorker()
	gpu, _, _ := resolveGPU(config, []DetectedGPU{{0, "NVIDIA GeForce RTX 4090"}, {1, "NVIDIA GeForce RTX 4090"}, {2, "NVIDIA H100 80GB HBM3"}}, true)
	if got := indexes(gpu); len(got) != 2 || gpu.MaxEncoderSessions != consumerNVENCSessions || gpu.Devices[0].Sessions != consumerNVENCSessions {
		t.Fatalf("consumer cards: %v, %+v", got, gpu)
	}
	config.GPUEncoderSessions = 12
	gpu, _, _ = resolveGPU(config, fourL4[:2], true)
	if gpu.MaxEncoderSessions != 12 || gpu.Devices[0].Sessions != 12 || gpu.Devices[1].Sessions != 12 {
		t.Fatalf("override: %+v", gpu)
	}
}

func TestCapacityReportsOnlyTheTranscoderGPUs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test double")
	}
	gpulocktest.FakeNvidiaSMI(t, map[string]string{
		"index,name": "0, NVIDIA L4\n1, NVIDIA L4\n2, NVIDIA L4",
		"encoder":    "0, 5\n1, 0\n2, 2",
	})
	config := transcodeWorker()
	config.SeatGPUs, config.StateDir = 2, t.TempDir()
	config.GPULockDirectory = filepath.Join(t.TempDir(), "gpu-locks")
	fleet, err := New(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	devices, all := fleet.EncoderGPUs()
	if all || len(devices) != 1 || devices[0].Index != 2 {
		t.Fatalf("transcoder GPUs %v (all %v), want GPU 2 alone", devices, all)
	}
	capacity := fleet.Capacity()
	if capacity.GPU == nil || capacity.GPU.MaxEncoderSessions != professionalNVENCSessions {
		t.Fatalf("capacity GPU %+v, want one L4's sessions", capacity.GPU)
	}
	if inUse := EncoderSessionsInUse(context.Background(), devices); inUse != 2 {
		t.Fatalf("sessions in use %d, want GPU 2's only", inUse)
	}
	if inUse := EncoderSessionsInUse(context.Background(), nil); inUse != 7 {
		t.Fatalf("sessions in use on every GPU %d, want 7", inUse)
	}
	if fleet.GPULockDirectory() != config.GPULockDirectory {
		t.Fatalf("lock directory %q", fleet.GPULockDirectory())
	}

	_, err = New(context.Background(), func() Config { c := config; c.GPUs = GPUSelection{Devices: []int{7}}; return c }())
	if err == nil || !strings.Contains(err.Error(), "GPU 7, which nvidia-smi does not list") {
		t.Fatalf("a fleet on an unlisted GPU: %v", err)
	}
}

func TestParseGPUs(t *testing.T) {
	for value, want := range map[string]GPUSelection{"": {Auto: true}, "auto": {Auto: true}, "none": {None: true}} {
		if got, err := ParseGPUs(value); err != nil || got.Auto != want.Auto || got.None != want.None {
			t.Fatalf("ParseGPUs(%q) = %+v, %v", value, got, err)
		}
	}
	if got, err := ParseGPUs("2,1"); err != nil || len(got.Devices) != 2 || got.Devices[0] != 1 {
		t.Fatalf("ParseGPUs list: %+v, %v", got, err)
	}
	for _, bad := range []string{"1,1", ",", "gpu0"} {
		if _, err := ParseGPUs(bad); err == nil {
			t.Fatalf("ParseGPUs(%q) accepted", bad)
		}
	}
}

func TestCheckGPUAtTheNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test double")
	}
	gpulocktest.FakeNvidiaSMI(t, map[string]string{"index,name": "0, NVIDIA L4\n1, NVIDIA L4"})
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	config := transcodeWorker()
	config.SeatGPUs, config.GPUShare, config.GPULockDirectory = 1, true, filepath.Join(blocker, "gpu-locks")
	if _, _, err := CheckGPU(context.Background(), config); err == nil || !strings.Contains(err.Error(), "--gpu-lock-dir") {
		t.Fatalf("an unusable lock directory beside seat GPUs: %v", err)
	}
	config.SeatGPUs, config.GPUShare = 0, false
	if gpu, _, err := CheckGPU(context.Background(), config); err != nil || len(indexes(gpu)) != 2 {
		t.Fatalf("no seat GPUs: the lock directory is not required: %v, %v", indexes(gpu), err)
	}
	config.SeatGPUs, config.GPULockDirectory = 2, filepath.Join(t.TempDir(), "gpu-locks")
	gpu, warning, err := CheckGPU(context.Background(), config)
	if err != nil || gpu != nil || !strings.Contains(warning, "--media-gpu-share") || !strings.Contains(warning, "--media-gpus") {
		t.Fatalf("every GPU a seat's: %v, %v, %q", gpu, err, warning)
	}
}
