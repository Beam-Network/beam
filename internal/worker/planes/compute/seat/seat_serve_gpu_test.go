//go:build unix

package seat

import (
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestServeContainerGPUWithoutReservation(t *testing.T) {
	gpu := serveContainerGPU(nil, "/scratch/gpu-locks")
	if gpu == nil || gpu.Kind != "none" || len(gpu.Args) != 0 {
		t.Fatalf("no-GPU seat: %+v", gpu)
	}
}

func TestServeContainerGPUPassesTheLockedDevices(t *testing.T) {
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	held, releaseHeld, err := computehost.AcquireGPUs(locks, 1, 2)
	if err != nil || !slices.Equal(held, []string{"0"}) {
		t.Fatalf("first lock: %v %v", held, err)
	}
	defer releaseHeld()
	devices, release, err := computehost.AcquireGPUs(locks, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	gpu := serveContainerGPU(devices, locks)
	want := []string{`--gpus="device=1"`, "--env=NVIDIA_DRIVER_CAPABILITIES=compute,utility", "--label=" + computehost.GPUOwnerLabel + "=" + computehost.GPUOwner(locks), "--label=" + computehost.GPUContainerLabel + "=1"}
	if gpu.Kind != "nvidia" || !slices.Equal(gpu.Args, want) {
		t.Fatalf("GPU seat: %+v, want args %v", gpu, want)
	}
	if _, _, err := computehost.AcquireGPUs(locks, 1, 2); err == nil {
		t.Fatal("a third execution got a GPU while both are locked")
	}
	release()
	again, releaseAgain, err := computehost.AcquireGPUs(locks, 1, 2)
	if err != nil || !slices.Equal(again, []string{"1"}) {
		t.Fatalf("the seat's GPU is not free after it ended: %v %v", again, err)
	}
	releaseAgain()

	two := serveContainerGPU([]string{"2", "3"}, locks)
	if two.Args[0] != `--gpus="device=2,3"` || !slices.Contains(two.Args, "--label="+computehost.GPUContainerLabel+"=2,3") ||
		!slices.Contains(two.Args, "--env=NVIDIA_DRIVER_CAPABILITIES=compute,utility") {
		t.Fatalf("two GPUs: %v", two.Args)
	}
}

func TestServeGPUContainerIsRemovedByTheNextGPUExecution(t *testing.T) {
	dir := t.TempDir()
	locks := filepath.Join(dir, "gpu-locks")
	removed := filepath.Join(dir, "removed")
	gpu := serveContainerGPU([]string{"1"}, locks)
	var owner, devices string
	for _, arg := range gpu.Args {
		if value, ok := strings.CutPrefix(arg, "--label="+computehost.GPUOwnerLabel+"="); ok {
			owner = value
		}
		if value, ok := strings.CutPrefix(arg, "--label="+computehost.GPUContainerLabel+"="); ok {
			devices = value
		}
	}

	engine := filepath.Join(dir, "docker")
	script := "#!/bin/sh\ncase \"$1\" in\nps) case \"$*\" in *\"label=" + computehost.GPUOwnerLabel + "=" + owner + " \"*) printf 'serve1 " + devices + "\\naction0 0\\n';; esac;;\nrm) shift 2; echo \"$@\" >> " + removed + ";;\nesac\n"
	if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := computehost.RemoveGPUContainers(engine, computehost.GPUOwner(locks), []string{"1"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(removed)
	if strings.TrimSpace(string(got)) != "serve1" {
		t.Fatalf("removed %q, want the serving container only", got)
	}
}
