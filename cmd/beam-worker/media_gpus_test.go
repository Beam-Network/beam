package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/worker/gpulock/gpulocktest"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
)

func transcodeFlags(t *testing.T, arguments ...string) *workerFlags {
	t.Helper()
	f := parseWorkerFlags(append([]string{"--media-roles", "transcode", "--media-region", "enam", "--media-egress-mbps", "1000",
		"--media-public-ip", "203.0.113.7"}, arguments...))
	gpuAuto, count, err := parseGPUCount(f.gpuCountValue)
	if err != nil || gpuAuto {
		t.Fatalf("--gpu-count %q: %v", f.gpuCountValue, err)
	}
	f.gpuCount = count
	return f
}

func TestMediaGPUFlagsReachTheMediaPlane(t *testing.T) {
	f := transcodeFlags(t, "--gpu-count", "2", "--gpu-lock-dir", "/run/test-gpu-locks", "--media-gpus", "2,3")
	config := mediaPlaneConfig(f, false)
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	var decoded mediaplane.Config
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	fleet, err := decoded.FleetConfig()
	if err != nil {
		t.Fatal(err)
	}
	if fleet.SeatGPUs != 2 || fleet.GPULockDirectory != "/run/test-gpu-locks" || !slices.Equal(fleet.GPUs.Devices, []int{2, 3}) || fleet.GPUShare {
		t.Fatalf("fleet GPU config %+v", fleet)
	}
	if err := decoded.Check(); err != nil {
		t.Fatalf("a split configuration: %v", err)
	}
	if devices := mediaGPUs(f); !slices.Equal(devices, []int{2, 3}) {
		t.Fatalf("media GPUs for --gpu-count auto: %v", devices)
	}

	overlap := transcodeFlags(t, "--gpu-count", "2", "--media-gpus", "1")
	if err := mediaPlaneConfig(overlap, false).Check(); err == nil || !strings.Contains(err.Error(), "overlaps the seat GPUs") {
		t.Fatalf("an overlapping list: %v", err)
	}
	shared := transcodeFlags(t, "--gpu-count", "2", "--media-gpus", "1", "--media-gpu-share")
	if err := mediaPlaneConfig(shared, false).Check(); err != nil {
		t.Fatalf("an overlapping list with --media-gpu-share: %v", err)
	}
	if devices := mediaGPUs(shared); devices != nil {
		t.Fatalf("shared media GPUs %v cap --gpu-count auto", devices)
	}
	if err := mediaPlaneConfig(transcodeFlags(t, "--media-gpus", "zero"), false).Check(); err == nil {
		t.Fatal("a bad --media-gpus was accepted")
	}
}

func TestMediaGPUWarningsAtStartup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test double")
	}
	gpulocktest.FakeNvidiaSMI(t, map[string]string{"index,name": "0, NVIDIA L4\n1, NVIDIA L4"})
	f := transcodeFlags(t, "--gpu-count", "2", "--gpu-lock-dir", filepath.Join(t.TempDir(), "gpu-locks"))
	warnings, err := mediaPlaneConfig(f, false).CheckGPUs(context.Background())
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "media.transcode gets no GPU") {
		t.Fatalf("every GPU a seat's: %q, %v", warnings, err)
	}
	t.Setenv("NVIDIA_VISIBLE_DEVICES", "1")
	f = transcodeFlags(t, "--gpu-lock-dir", filepath.Join(t.TempDir(), "gpu-locks"))
	warnings, err = mediaPlaneConfig(f, false).CheckGPUs(context.Background())
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "NVIDIA_VISIBLE_DEVICES=1") {
		t.Fatalf("a GPU subset: %q, %v", warnings, err)
	}
}
