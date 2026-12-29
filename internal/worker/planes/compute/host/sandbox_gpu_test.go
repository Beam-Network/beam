//go:build unix

package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func statefulDocker(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(filepath.Join(state, "containers"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
state='` + state + `'
case "$1" in
--version) echo "Docker version 27.3.1, build ce12230" ;;
ps)
	if [ -f "$state/down" ]; then
		echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2
		exit 1
	fi
	owner=""
	for arg in "$@"; do
		case "$arg" in label=` + GPUOwnerLabel + `=*) owner="${arg#label=` + GPUOwnerLabel + `=}" ;; esac
	done
	for file in "$state"/containers/*; do
		[ -f "$file" ] || continue
		read -r name devices holder < "$file"
		[ "$holder" = "$owner" ] && echo "$name $devices"
	done
	;;
rm)
	shift 2
	for name in "$@"; do
		[ -f "$state/containers/$name" ] || continue
		read -r _ devices _ < "$state/containers/$name"
		for device in $(echo "$devices" | tr , ' '); do rmdir "$state/gpu-$device" 2>/dev/null; done
		rm -f "$state/containers/$name"
		echo "$name" >> "$state/removed"
	done
	;;
run)
	name="" devices="" owner="" workspace=""
	for arg in "$@"; do
		case "$arg" in
		--name=*) name="${arg#--name=}" ;;
		--label=` + GPUContainerLabel + `=*) devices="${arg#--label=` + GPUContainerLabel + `=}" ;;
		--label=` + GPUOwnerLabel + `=*) owner="${arg#--label=` + GPUOwnerLabel + `=}" ;;
		--mount=type=bind,src=*,dst=/workspace) workspace="${arg#--mount=type=bind,src=}"; workspace="${workspace%,dst=/workspace}" ;;
		esac
	done
	for device in $(echo "$devices" | tr , ' '); do
		mkdir "$state/gpu-$device" 2>/dev/null || echo "$name runs on GPU $device, held by another container" >> "$state/shared"
	done
	echo "$name $devices $owner" > "$state/containers/$name"
	while [ ! -f "$state/finish" ] && [ -d "$state" ]; do sleep 0.02; done
	printf '{"ok":true,"result":{"devices":"%s"}}' "$devices" > "$workspace/result.json"
	for device in $(echo "$devices" | tr , ' '); do rmdir "$state/gpu-$device" 2>/dev/null; done
	rm -f "$state/containers/$name"
	;;
esac
`
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(state, "finish"), nil, 0o644) })
	return docker, state
}

func gpuTestSandbox() contracts.ActionSandbox {
	return contracts.ActionSandbox{Runtime: SandboxOCI, OCIImage: "registry.example/train@sha256:" + strings.Repeat("a", 64),
		Command: []string{"torchrun"}}
}

func TestTwoGPUWorkersOnOneHostNeverShareADevice(t *testing.T) {
	host := t.TempDir()
	docker, state := statefulDocker(t)
	locks := filepath.Join(host, "run", "beam-worker", "gpu-locks")
	type gpuWorker struct {
		directory string
		handler   *Handler
	}
	var workers []gpuWorker
	for _, name := range []string{"worker-a", "worker-b"} {
		directory := filepath.Join(host, name)
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(directory)
		handler, err := NewHandler(Config{ScratchRoot: "data/worker/action-scratch", OCIBinary: docker, GPUCount: 2,
			GPULockDirectory: locks}, false)
		if err != nil {
			t.Fatal(err)
		}
		workers = append(workers, gpuWorker{directory: directory, handler: handler})
	}

	lock := func(worker gpuWorker) ([]string, func(), error) {
		t.Chdir(worker.directory)
		return worker.handler.LockGPUs(1)
	}
	type outcome struct {
		devices []string
		result  SandboxResult
		err     error
	}
	outcomes := make(chan outcome, len(workers))
	for _, worker := range workers {
		devices, release, err := lock(worker)
		if err != nil {
			t.Fatal(err)
		}
		execution := SandboxExecution{Sandbox: gpuTestSandbox(), ActionRoot: t.TempDir(), Workspace: t.TempDir(),
			MemoryLimitMB: 1024, CPUMillis: 1000, GPUDevices: devices, GPULockDirectory: worker.handler.Config.GPULockDirectory}
		go func() {
			defer release()
			result, err := worker.handler.Runner.Execute(context.Background(), execution)
			outcomes <- outcome{devices: devices, result: result, err: err}
		}()
	}
	computetest.WaitFor(t, func() bool {
		entries, _ := os.ReadDir(filepath.Join(state, "containers"))
		return len(entries) == 2
	})
	for _, worker := range workers {
		if devices, release, err := lock(worker); err == nil {
			release()
			t.Fatalf("a third execution got GPU %v while both are held", devices)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "finish"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var held []string
	for range workers {
		done := <-outcomes
		if done.err != nil {
			t.Fatal(done.err)
		}
		if want := `{"devices":"` + strings.Join(done.devices, ",") + `"}`; string(done.result.Result) != want {
			t.Fatalf("result %s, want %s", done.result.Result, want)
		}
		held = append(held, done.devices...)
	}
	if shared, err := os.ReadFile(filepath.Join(state, "shared")); err == nil {
		t.Fatalf("a GPU was shared: %s", shared)
	}
	slices.Sort(held)
	if !slices.Equal(held, []string{"0", "1"}) {
		t.Fatalf("the two Workers ran on GPUs %v, want 0 and 1", held)
	}
}

func TestGPUGateRefusesGPUWorkUntilTheDockerDaemonIsUp(t *testing.T) {
	docker, state := statefulDocker(t)
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	if err := os.WriteFile(filepath.Join(state, "down"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "containers", "leftover"), []byte("leftover 1 "+GPUOwner(locks)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var logs []string
	logged := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(logs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := startGPUGate(ctx, docker, locks, 2, 10*time.Millisecond, func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	})
	handler, err := NewHandler(Config{ScratchRoot: t.TempDir(), OCIBinary: docker, GPUCount: 2, GPULockDirectory: locks,
		GPUGate: gate, RegistryHosts: []string{"registry.example"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	action := contracts.ActionExecution{TaskID: "task-1", ActionPackageName: "@beam/train", ArtifactSHA256: strings.Repeat("b", 64),
		Sandbox: gpuTestSandbox(), RegistryArtifact: &contracts.ActionRegistryArtifact{URL: "https://registry.example/train"}}
	gpuWork, otherWork := domain.Spec{Resources: domain.Resources{GPUCount: 1}}, domain.Spec{Resources: domain.Resources{CPUMillis: 1000}}
	const daemonDown = "Cannot connect to the Docker daemon"

	computetest.WaitFor(t, func() bool { return len(logged()) > 0 })
	time.Sleep(50 * time.Millisecond)
	if lines := logged(); len(lines) != 1 || !strings.Contains(lines[0], "GPU work refused") || !strings.Contains(lines[0], daemonDown) {
		t.Fatalf("logged %q, want one line with the daemon's reason", lines)
	}
	if err := handler.Validate(gpuWork, action); err == nil || !strings.Contains(err.Error(), daemonDown) {
		t.Fatalf("GPU work while the daemon is down: %v", err)
	}
	if err := handler.Validate(otherWork, action); err != nil {
		t.Fatalf("other work while the daemon is down: %v", err)
	}

	if err := os.Remove(filepath.Join(state, "down")); err != nil {
		t.Fatal(err)
	}
	computetest.WaitFor(t, func() bool { return gate.Refused() == nil })
	if err := handler.Validate(gpuWork, action); err != nil {
		t.Fatalf("GPU work once the daemon is up: %v", err)
	}
	if removed, _ := os.ReadFile(filepath.Join(state, "removed")); strings.TrimSpace(string(removed)) != "leftover" {
		t.Fatalf("removed %q, want the leftover container", removed)
	}
	if lines := logged(); len(lines) != 2 || !strings.Contains(lines[1], "GPU work accepted") {
		t.Fatalf("logged %q, want the acceptance last", lines)
	}
}

func TestGPULockDirectoryIsSharedSafely(t *testing.T) {
	root := t.TempDir()
	locks := filepath.Join(root, "beam-worker", "gpu-locks")
	devices, release, err := AcquireGPUs(locks, 1, 1)
	if err != nil || !slices.Equal(devices, []string{"0"}) {
		t.Fatalf("lock: %v %v", devices, err)
	}
	release()
	if info, err := os.Stat(locks); err != nil || info.Mode().Perm() != 0o777 || info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("lock directory: %v %v, want 1777", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Join(locks, "0.lock")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("lock file: %v %v, want 0644", info.Mode(), err)
	}

	target := filepath.Join(root, "elsewhere")
	if err := os.Symlink(target, filepath.Join(locks, "1.lock")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AcquireGPUs(locks, 2, 2); err == nil {
		t.Fatal("a symbolic link was taken for a lock file")
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatal("the symbolic link's target was created")
	}

	docker, _ := statefulDocker(t)
	if err := removeLeftoverGPUContainers(docker, locks, 2); err == nil {
		t.Fatal("the startup cleanup succeeded with a lock file it cannot open")
	}

	open := filepath.Join(root, "open")
	if err := os.Mkdir(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AcquireGPUs(open, 1, 1); err == nil || !strings.Contains(err.Error(), "sticky") {
		t.Fatalf("a directory writable by all without the sticky bit: %v", err)
	}
}

func TestCPUOnlyOCIArgumentsAreUnchanged(t *testing.T) {
	code, workspace := t.TempDir(), t.TempDir()
	image := "registry.example/train@sha256:" + strings.Repeat("a", 64)
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = SandboxNobodyID, SandboxNobodyID
	}
	user := "--user=" + strconv.Itoa(uid) + ":" + strconv.Itoa(gid)
	common := []string{"/bin/echo", "run", "--rm", "--pull=never", "--network=none", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=64",
		"--memory=268435456", "--cpus=1.500", user, "--tmpfs=/tmp:rw,noexec,nosuid,nodev,size=67108864",
		"--mount=type=bind,src=" + code + ",dst=/action,readonly",
		"--mount=type=bind,src=" + workspace + ",dst=/workspace", "--workdir=/workspace"}
	for _, tc := range []struct {
		name      string
		execution SandboxExecution
		want      []string
	}{
		{"task", SandboxExecution{ActionRoot: code, ActionEntrypoint: "main.py", MemoryLimitMB: 256, CPUMillis: 1500},
			append(slices.Clone(common), "--env=BEAM_ACTION_ENTRYPOINT=/action/main.py",
				"--env=BEAM_ACTION_REQUEST=/workspace/request.json", "--env=BEAM_ACTION_RESULT=/workspace/result.json",
				"--env=BEAM_HOST_RPC_DIR=/workspace/rpc",
				"registry.example/train@sha256:"+strings.Repeat("a", 64), "python3", "/action/main.py")},
		{"session with labels and shm", SandboxExecution{ActionRoot: code, MemoryLimitMB: 256, CPUMillis: 1500,
			Interactive: true, SHMBytes: 1 << 30, WorkloadID: "workload-1", AttemptID: "attempt-1"},
			append(slices.Clone(common), "--label=beam.worker.workload=workload-1", "--label=beam.worker.attempt=attempt-1",
				"--env=BEAM_ACTION_REQUEST=/workspace/request.json", "--env=BEAM_ACTION_RESULT=/workspace/result.json",
				"--env=BEAM_HOST_RPC_DIR=/workspace/rpc", "--interactive", "--shm-size=1073741824",
				"registry.example/train@sha256:"+strings.Repeat("a", 64), "python3", "/action/main.py")},

		{"seat with its scratch bound", SandboxExecution{ActionRoot: code, MemoryLimitMB: 256, CPUMillis: 1500,
			WorkloadID: "workload-1", AttemptID: "attempt-1", ScratchLimit: 1 << 30},
			append(slices.Clone(common), "--label=beam.worker.workload=workload-1", "--label=beam.worker.attempt=attempt-1",
				"--ulimit=fsize=1073741824", "--ulimit=core=0", "--log-driver=none",
				"--env=BEAM_ACTION_REQUEST=/workspace/request.json", "--env=BEAM_ACTION_RESULT=/workspace/result.json",
				"--env=BEAM_HOST_RPC_DIR=/workspace/rpc",
				"registry.example/train@sha256:"+strings.Repeat("a", 64), "python3", "/action/main.py")},
	} {
		tc.execution.Sandbox = contracts.ActionSandbox{Runtime: SandboxOCI, OCIImage: image, Command: []string{"python3", "/action/main.py"}}
		tc.execution.Workspace = workspace
		runner := newStrongSandboxRunner("/bin/echo", "", 0, nil).(*strongSandboxRunner)
		command, removeContainer, err := runner.ociCommand(context.Background(), tc.execution)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !slices.Equal(command.Args, tc.want) {
			t.Errorf("%s: arguments\n%q\nwant\n%q", tc.name, command.Args, tc.want)
		}
		if command.SysProcAttr != nil || removeContainer != nil {
			t.Errorf("%s: a CPU-only sandbox got process attributes or a container removal", tc.name)
		}
	}
}

func TestGPUSandboxPinsTheDriverCapabilities(t *testing.T) {
	docker, _ := statefulDocker(t)
	runner := newStrongSandboxRunner(docker, "", 0, nil).(*strongSandboxRunner)
	image := "registry.example/train@sha256:" + strings.Repeat("a", 64)
	execution := SandboxExecution{Sandbox: gpuTestSandbox(), ActionRoot: t.TempDir(), Workspace: t.TempDir(),
		MemoryLimitMB: 256, CPUMillis: 1000, GPUDevices: []string{"0", "1"},
		GPULockDirectory: filepath.Join(t.TempDir(), "gpu-locks")}
	command, _, err := runner.ociCommand(context.Background(), execution)
	if err != nil {
		t.Fatal(err)
	}
	gpus := slices.Index(command.Args, `--gpus="device=0,1"`)
	capabilities := slices.Index(command.Args, "--env=NVIDIA_DRIVER_CAPABILITIES=compute,utility")
	imageAt := slices.Index(command.Args, image)
	if gpus < 0 || imageAt < 0 || capabilities != gpus+1 || capabilities > imageAt {
		t.Fatalf("GPU seat arguments without the pinned capabilities after its GPUs, before its image:\n%q", command.Args)
	}
	count := 0
	for _, argument := range command.Args {
		if strings.Contains(argument, "NVIDIA_DRIVER_CAPABILITIES") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("NVIDIA_DRIVER_CAPABILITIES set %d times: %q", count, command.Args)
	}

	execution.GPUDevices, execution.GPULockDirectory = nil, ""
	command, _, err = runner.ociCommand(context.Background(), execution)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(command.Args, " "), "NVIDIA_DRIVER_CAPABILITIES") {
		t.Fatalf("CPU-only container got driver capabilities: %q", command.Args)
	}
}

func TestGPUGateSettlesOnceTheLeftoversAreRemoved(t *testing.T) {
	select {
	case <-(*GPUGate)(nil).Settled():
	default:
		t.Fatal("a nil gate is settled")
	}
	docker, state := statefulDocker(t)
	locks := filepath.Join(t.TempDir(), "gpu-locks")
	if err := os.WriteFile(filepath.Join(state, "containers", "crashed-plane"), []byte("crashed-plane 0 "+GPUOwner(locks)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gate := startGPUGate(ctx, docker, locks, 1, time.Hour, func(string, ...any) {})
	select {
	case <-gate.Settled():
	case <-time.After(10 * time.Second):
		t.Fatal("the gate did not settle")
	}
	if err := gate.Refused(); err != nil {
		t.Fatalf("settled with the leftovers removed, still refused: %v", err)
	}
	if removed, _ := os.ReadFile(filepath.Join(state, "removed")); strings.TrimSpace(string(removed)) != "crashed-plane" {
		t.Fatalf("removed %q before settling, want the crashed plane's container", removed)
	}

	down, downState := statefulDocker(t)
	if err := os.WriteFile(filepath.Join(downState, "down"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	closed := startGPUGate(ctx, down, filepath.Join(t.TempDir(), "gpu-locks"), 1, time.Hour, func(string, ...any) {})
	select {
	case <-closed.Settled():
	case <-time.After(10 * time.Second):
		t.Fatal("a gate whose first attempt failed did not settle")
	}
	if closed.Refused() == nil {
		t.Fatal("a gate whose removal failed admits GPU work")
	}
}
