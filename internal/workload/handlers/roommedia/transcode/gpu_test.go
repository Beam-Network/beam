//go:build unix

package transcode

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/gpulock"
	"github.com/Beam-Network/beam/internal/worker/gpulock/gpulocktest"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

func resetEncoders(t *testing.T) {
	t.Helper()
	encoderSessions.Store(0)
	deviceSessions.Lock()
	deviceSessions.inUse = map[int]int64{}
	deviceSessions.Unlock()
	leftoversPending.Store(false)
}

func fleetTranscoder(lockDirectory string, devices ...broadcast.GPUDevice) broadcast.TranscodeConfig {
	total := int64(0)
	for _, device := range devices {
		total += device.Sessions
	}
	return broadcast.TranscodeConfig{Runtime: "oci", GPU: "auto", EncoderSessions: int(total), FleetGPUs: true,
		GPUDevices: devices, GPULockDirectory: lockDirectory, WorkerID: "wk_media"}
}

func TestTranscoderAndGPUSeatsNeverDoubleBookAGPU(t *testing.T) {
	resetEncoders(t)
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	config := fleetTranscoder(locks, broadcast.GPUDevice{Index: 0, Sessions: 16}, broadcast.GPUDevice{Index: 1, Sessions: 16})
	if !GPUAvailable(config) {
		t.Fatal("the fleet gave the transcoder GPUs, NVENC is not available")
	}

	seat, releaseSeat, err := computehost.AcquireGPUs(locks, 1, 2)
	if err != nil || !slices.Equal(seat, []string{"0"}) {
		t.Fatalf("seat: %v, %v", seat, err)
	}
	first, err := acquireEncoder(config, 4, -1)
	if err != nil || first.device != "1" {
		t.Fatalf("a transcoder session beside the seat on GPU 0 got %+v, %v; want GPU 1", first, err)
	}
	second, err := acquireEncoder(config, 4, -1)
	if err != nil || second.device != "1" {
		t.Fatalf("a second session got %+v, %v; want GPU 1 (GPU 0 is the seat's)", second, err)
	}
	if _, _, err := computehost.AcquireGPUs(locks, 1, 2); !errors.As(err, new(*gpulock.BusyError)) {
		t.Fatalf("a second seat while GPU 1 encodes: %v, want busy", err)
	}
	releaseSeat()
	third, err := acquireEncoder(config, 4, -1)
	if err != nil || third.device != "0" {
		t.Fatalf("a session once the seat ended got %+v, %v; want the idle GPU 0", third, err)
	}
	if _, _, err := computehost.AcquireGPUs(locks, 1, 2); err == nil {
		t.Fatal("a seat took a GPU while transcoder sessions encode on both")
	}
	for _, lease := range []*encoderLease{first, second, third} {
		lease.release()
		lease.release()
	}
	if inUse, _ := EncoderSessions(config); inUse != 0 {
		t.Fatalf("%d NVENC sessions still counted", inUse)
	}
	both, releaseBoth, err := computehost.AcquireGPUs(locks, 2, 2)
	if err != nil || len(both) != 2 {
		t.Fatalf("a two-GPU seat once the transcoder stopped: %v, %v", both, err)
	}
	if _, err := acquireEncoder(config, 4, -1); !errors.Is(err, errNoGPU) {
		t.Fatalf("a transcoder session while a seat holds every GPU: %v, want no free GPU (the session plans on the CPU)", err)
	}
	if inUse, _ := EncoderSessions(config); inUse != 0 {
		t.Fatalf("a refused session left %d NVENC sessions counted", inUse)
	}
	releaseBoth()
}

func TestTranscoderDeviceBudget(t *testing.T) {
	resetEncoders(t)
	config := fleetTranscoder("", broadcast.GPUDevice{Index: 2, Sessions: 6}, broadcast.GPUDevice{Index: 3, Sessions: 6})
	a, err := acquireEncoder(config, 4, -1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := acquireEncoder(config, 4, -1)
	if err != nil || b.device == a.device {
		t.Fatalf("two 4-session runs on 6-session GPUs: %s and %+v, %v; want one each", a.device, b, err)
	}
	if _, err := acquireEncoder(config, 4, -1); !errors.Is(err, errNoGPU) {
		t.Fatalf("a third run that no device has room for: %v", err)
	}
	if inUse, _ := EncoderSessions(config); inUse != 8 {
		t.Fatalf("%d NVENC sessions counted after a refused run, want 8", inUse)
	}
	if _, err := acquireEncoder(config, 5, -1); !errors.Is(err, errNoSessions) {
		t.Fatalf("a run over the Worker's 12 sessions: %v", err)
	}
	cpu, err := acquireEncoder(config, 0, -1)
	if err != nil || cpu.device != "" {
		t.Fatalf("a CPU plan: %+v, %v", cpu, err)
	}
	cpu.release()
	a.release()
	b.release()
}

func TestTranscoderContainerArgs(t *testing.T) {
	locks := "/run/beam-worker/gpu-locks"
	config := fleetTranscoder(locks)
	args := strings.Join(containerArgs(config, "1"), " ")
	for _, want := range []string{"--label " + ContainerWorkerLabel + "=wk_media", "--label " + ContainerGPULabel + "=1",
		"--label " + ContainerGPUOwnerLabel + "=" + gpulock.Owner(locks), "--gpus device=1"} {
		if !strings.Contains(args, want) {
			t.Fatalf("GPU container args %q miss %q", args, want)
		}
	}
	if strings.Contains(args, computehost.GPUOwnerLabel) || strings.Contains(args, computehost.GPUContainerLabel) {
		t.Fatalf("transcoder containers carry the GPU action labels: %q", args)
	}
	if args := strings.Join(containerArgs(config, ""), " "); strings.Contains(args, "--gpus") || !strings.Contains(args, ContainerWorkerLabel) {
		t.Fatalf("CPU container args %q", args)
	}
	if args := strings.Join(containerArgs(config, "all"), " "); !strings.Contains(args, "--gpus all") {
		t.Fatalf("every-GPU container args %q", args)
	}
}

func TestLeftoverRemovalStaysWithinItsPlane(t *testing.T) {
	resetEncoders(t)
	docker, state := gpulocktest.LabelDocker(t)
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	owner := gpulock.Owner(locks)
	gpulocktest.AddContainer(t, state, "action-gpu", map[string]string{computehost.GPUOwnerLabel: owner, computehost.GPUContainerLabel: "0"})
	gpulocktest.AddContainer(t, state, "transcode-gpu", map[string]string{ContainerWorkerLabel: "wk_media", ContainerGPULabel: "1", ContainerGPUOwnerLabel: owner})
	gpulocktest.AddContainer(t, state, "transcode-cpu", map[string]string{ContainerWorkerLabel: "wk_media"})
	gpulocktest.AddContainer(t, state, "transcode-other", map[string]string{ContainerWorkerLabel: "wk_other"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := computehost.StartGPUGate(ctx, docker, locks, 2, func(string, ...any) {})
	select {
	case <-gate.Settled():
	case <-time.After(10 * time.Second):
		t.Fatal("the GPU gate did not settle")
	}
	if err := gate.Refused(); err != nil {
		t.Fatal(err)
	}
	if removed := gpulocktest.Removed(state); !slices.Equal(removed, []string{"action-gpu"}) {
		t.Fatalf("the GPU gate removed %v, want the GPU action container alone", removed)
	}

	gpulocktest.AddContainer(t, state, "action-gpu-live", map[string]string{computehost.GPUOwnerLabel: owner, computehost.GPUContainerLabel: "0"})
	config := fleetTranscoder(locks, broadcast.GPUDevice{Index: 1, Sessions: 16})
	config.OCIBinary = docker
	settled := StartLeftoverRemoval(ctx, config, func(string, ...any) {})
	select {
	case <-settled:
	case <-time.After(10 * time.Second):
		t.Fatal("the transcoder's leftover removal did not settle")
	}
	if running := gpulocktest.Running(state); !slices.Equal(running, []string{"action-gpu-live", "transcode-other"}) {
		t.Fatalf("running after the media plane's removal %v, want the live GPU action and the other Worker's transcoder", running)
	}
	if !GPUAvailable(config) {
		t.Fatal("GPU encoding refused once the leftovers are removed")
	}
}

func TestGPUEncodingWaitsForTheLeftoverRemoval(t *testing.T) {
	resetEncoders(t)
	defer resetEncoders(t)
	config := fleetTranscoder("", broadcast.GPUDevice{Index: 0, Sessions: 16})
	config.OCIBinary = filepath.Join(t.TempDir(), "no-docker")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logged []string
	settled := startLeftoverRemoval(ctx, config, time.Hour, func(format string, _ ...any) { logged = append(logged, format) })
	select {
	case <-settled:
	case <-time.After(10 * time.Second):
		t.Fatal("a failed first removal did not settle")
	}
	if GPUAvailable(config) {
		t.Fatal("GPU encoding accepted while the leftovers may still encode")
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "GPU encoding refused") {
		t.Fatalf("logged %q", logged)
	}
}

func TestSharedTranscoderKeepsSeatGPUsPlaceable(t *testing.T) {
	resetEncoders(t)
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	config := fleetTranscoder(locks, broadcast.GPUDevice{Index: 0, Sessions: 8}, broadcast.GPUDevice{Index: 1, Sessions: 8},
		broadcast.GPUDevice{Index: 2, Sessions: 8}, broadcast.GPUDevice{Index: 3, Sessions: 4})
	config.SeatGPUs = 3
	var leases []*encoderLease
	take := func(want string) {
		t.Helper()
		lease, err := acquireEncoder(config, 4, -1)
		if err != nil || lease.device != want {
			t.Fatalf("session %d on %+v, %v; want GPU %s", len(leases)+1, lease, err, want)
		}
		leases = append(leases, lease)
	}
	take("3")
	take("2")
	take("2")
	devices, release, err := computehost.AcquireGPUs(locks, 2, 3)
	if err != nil || !slices.Equal(devices, []string{"0", "1"}) {
		t.Fatalf("a two-GPU seat beside three transcoder sessions: %v, %v; want GPUs 0,1", devices, err)
	}
	release()

	leases[0].release()
	again, err := acquireEncoder(config, 4, 2)
	if err != nil || again.device != "3" {
		t.Fatalf("a later run preferring the full GPU 2 got %+v, %v; want the freed GPU 3", again, err)
	}
	again.release()
	again, err = acquireEncoder(config, 4, 3)
	if err != nil || again.device != "3" {
		t.Fatalf("a later run preferring GPU 3: %+v, %v", again, err)
	}
	for _, lease := range append(leases, again) {
		lease.release()
	}
}

func TestEncoderLockFollowsItsProcessAndContainer(t *testing.T) {
	resetEncoders(t)
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	config := fleetTranscoder(locks, broadcast.GPUDevice{Index: 0, Sessions: 16})
	config.Runtime, config.FFmpeg = "local", "/bin/sh"
	lease, err := acquireEncoder(config, 2, -1)
	if err != nil {
		t.Fatal(err)
	}
	process, err := startFFmpeg(context.Background(), config, []string{"-c", "exec sleep 30"}, lease)
	if err != nil {
		t.Fatal(err)
	}
	lease.release()
	if _, _, err := computehost.AcquireGPUs(locks, 1, 1); err == nil {
		t.Fatal("a seat took the GPU while the encoder process still holds its lock")
	}
	_ = process.cmd.Process.Kill()
	_ = process.cmd.Wait()
	devices, release, err := computehost.AcquireGPUs(locks, 1, 1)
	if err != nil || len(devices) != 1 {
		t.Fatalf("a seat once the encoder process ended: %v, %v", devices, err)
	}
	release()

	stuck, err := acquireEncoder(config, 2, -1)
	if err != nil {
		t.Fatal(err)
	}
	retry, attempts := releaseRetry, releaseAttempts
	releaseRetry, releaseAttempts = 10*time.Millisecond, 50
	defer func() { releaseRetry, releaseAttempts = retry, attempts }()
	removed := make(chan struct{})
	tries := 0
	remove := func() error {
		if tries++; tries < 3 {
			return errors.New("daemon busy")
		}
		close(removed)
		return nil
	}
	stuck.releaseAfterRemoval(errors.New("daemon busy"), remove, func(string, ...any) {})
	if _, _, err := computehost.AcquireGPUs(locks, 1, 1); err == nil {
		t.Fatal("a seat took the GPU of an encoder container not removed yet")
	}
	select {
	case <-removed:
	case <-time.After(10 * time.Second):
		t.Fatal("the removal was not retried")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		devices, release, err := computehost.AcquireGPUs(locks, 1, 1)
		if err == nil && len(devices) == 1 {
			release()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the GPU was not given back once its container was removed: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
