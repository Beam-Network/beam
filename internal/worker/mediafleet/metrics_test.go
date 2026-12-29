package mediafleet

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Beam-Network/beam/internal/worker/gpulock/gpulocktest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func near(value *float64, want float64) bool { return value != nil && math.Abs(*value-want) < 1e-9 }

func TestGPUUtilisation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test double")
	}
	gpulocktest.FakeNvidiaSMI(t, map[string]string{"utilization.encoder": "0, 40, 10\n1, [N/A], 30\n2, 80, 50"})
	gpu, encoder := GPUUtilisation(context.Background(), []EncoderGPU{{Index: 0}, {Index: 1}})
	if !near(gpu, 0.4) || !near(encoder, 0.2) {
		t.Fatalf("GPUs 0 and 1: gpu %v encoder %v, want 0.4 (GPU 1 unknown) and 0.2", gpu, encoder)
	}
	if gpu, encoder = GPUUtilisation(context.Background(), nil); !near(gpu, 0.6) || !near(encoder, 0.3) {
		t.Fatalf("every GPU: gpu %v encoder %v, want 0.6 and 0.3", gpu, encoder)
	}

	gpulocktest.FakeNvidiaSMI(t, map[string]string{"utilization.gpu?--format": "0, 25"})
	if gpu, encoder = GPUUtilisation(context.Background(), nil); !near(gpu, 0.25) || encoder != nil {
		t.Fatalf("driver without NVENC utilisation: gpu %v encoder %v, want 0.25 and none", gpu, encoder)
	}

	t.Setenv("PATH", t.TempDir())
	if gpu, encoder = GPUUtilisation(context.Background(), nil); gpu != nil || encoder != nil {
		t.Fatalf("no nvidia-smi: gpu %v encoder %v, want none", gpu, encoder)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func procStat(pid int, command string, group, pages int64) string {
	return fmt.Sprintf("%d (%s) S 1 %d %d 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 100 1000000 %d 0 0\n", pid, command, group, group, pages)
}

func TestPlaneMemory(t *testing.T) {
	proc, cgroup := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(proc, "self", "stat"), procStat(500, "beam-worker", 500, 100))
	writeFile(t, filepath.Join(proc, "500", "stat"), procStat(500, "beam-worker", 500, 100))
	writeFile(t, filepath.Join(proc, "501", "stat"), procStat(501, "ffmpeg (rendition) 2)", 500, 50))
	writeFile(t, filepath.Join(proc, "600", "stat"), procStat(600, "python3", 600, 999))
	if err := os.MkdirAll(filepath.Join(proc, "700"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(proc, "net", "stat"), "not a process")
	writeFile(t, filepath.Join(proc, "self", "cgroup"), "0::/system.slice/beam-worker.service\n")
	writeFile(t, filepath.Join(cgroup, "system.slice", "beam-worker.service", "memory.max"), "max\n")
	writeFile(t, filepath.Join(cgroup, "system.slice", "memory.max"), "8589934592\n")

	used, limit := planeMemory(proc, cgroup)
	if want := 150 * int64(os.Getpagesize()); used == nil || *used != want {
		t.Fatalf("used %v, want %d (the plane's group only)", used, want)
	}
	if limit == nil || *limit != 8_589_934_592 {
		t.Fatalf("limit %v, want the parent cgroup's 8 GiB", limit)
	}

	writeFile(t, filepath.Join(cgroup, "system.slice", "memory.max"), "max\n")
	if _, limit = planeMemory(proc, cgroup); limit != nil {
		t.Fatalf("limit %v, want none when unlimited", *limit)
	}
	writeFile(t, filepath.Join(proc, "self", "cgroup"), "12:memory:/beam\n")
	if _, limit = planeMemory(proc, cgroup); limit != nil {
		t.Fatalf("limit %v, want none on cgroup v1", *limit)
	}
	if used, limit = planeMemory(t.TempDir(), cgroup); used != nil || limit != nil {
		t.Fatalf("no /proc: used %v limit %v, want none", used, limit)
	}
}

func TestCapacityCarriesLoadMetrics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test double")
	}
	gpu, encoder, used, limit := 0.42, 0.35, int64(3_221_225_472), int64(8_589_934_592)
	gpulocktest.FakeNvidiaSMI(t, map[string]string{"index,name": "0, NVIDIA L4"})
	config := transcodeWorker()
	config.StateDir = t.TempDir()
	fleet, err := New(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	fleet.gpuRatio, fleet.encoderRatio, fleet.memoryUsed, fleet.memoryLimit = &gpu, &encoder, &used, &limit
	load := fleet.Capacity().Load
	if !near(load.GPURatio, 0.42) || !near(load.EncoderRatio, 0.35) || load.MemoryUsedBytes == nil || *load.MemoryUsedBytes != used ||
		load.MemoryLimitBytes == nil || *load.MemoryLimitBytes != limit {
		t.Fatalf("load %+v, want every metric", load)
	}
	if err := contracts.ValidateWorkerMediaCapacity(*fleet.Capacity()); err != nil {
		t.Fatalf("capacity with metrics refused: %v", err)
	}

	cpuOnly, err := New(context.Background(), ingestWorker())
	if err != nil {
		t.Fatal(err)
	}
	cpuOnly.gpuRatio, cpuOnly.encoderRatio, cpuOnly.memoryUsed = &gpu, &encoder, &used
	if load := cpuOnly.Capacity().Load; load.GPURatio != nil || load.EncoderRatio != nil || load.MemoryUsedBytes == nil {
		t.Fatalf("Worker without NVENC: load %+v, want memory and no GPU metrics", load)
	}
}
