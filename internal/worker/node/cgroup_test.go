package node

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func fakeCgroupfs(t *testing.T, controllers string, pids ...string) (CgroupConfig, string) {
	t.Helper()
	root := t.TempDir()
	unit := filepath.Join(root, "system.slice", "beam-worker.service")
	if err := os.MkdirAll(unit, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "cgroup.controllers"), "cpuset cpu io memory pids\n")
	write(t, filepath.Join(unit, "cgroup.controllers"), controllers+"\n")
	write(t, filepath.Join(unit, "cgroup.procs"), strings.Join(pids, "\n")+"\n")
	self := filepath.Join(t.TempDir(), "cgroup")
	write(t, self, "0::/system.slice/beam-worker.service\n")

	return CgroupConfig{Root: root, SelfCgroup: self,
		Delegated: func(string) (bool, error) { return true, nil },
		ParentOf:  func(int) (int, error) { return os.Getpid(), nil }}, unit
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fields(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

func TestCgroupsPlaceEachPlaneInItsOwnGroup(t *testing.T) {
	config, unit := fakeCgroupfs(t, "cpu io memory pids", "100", "200")
	cgroups, err := DetectCgroups(config)
	if err != nil {
		t.Fatal(err)
	}
	if cgroups.Dir() != unit || !slices.Equal(cgroups.Controllers(), []string{"memory", "cpu"}) {
		t.Fatalf("cgroups: %s %v", cgroups.Dir(), cgroups.Controllers())
	}
	if got := fields(t, filepath.Join(unit, "node", "cgroup.procs")); !slices.Equal(got, []string{"100", "200", strconv.Itoa(os.Getpid())}) {
		t.Fatalf("node/cgroup.procs: %v", got)
	}
	if got := fields(t, filepath.Join(unit, "cgroup.subtree_control")); !slices.Equal(got, []string{"+memory", "+cpu"}) {
		t.Fatalf("subtree_control: %v", got)
	}
	media, err := cgroups.Plane("media", PlaneLimits{MemoryBytes: 4 << 30, CPUMillis: 2500})
	if err != nil {
		t.Fatal(err)
	}
	if media.Path != filepath.Join(unit, "plane-media") {
		t.Fatalf("media cgroup: %s", media.Path)
	}
	for file, want := range map[string]string{"memory.max": "4294967296", "memory.oom.group": "1", "cpu.max": "250000 100000"} {
		if got := strings.Join(fields(t, filepath.Join(media.Path, file)), " "); got != want {
			t.Fatalf("%s = %q, want %q", file, got, want)
		}
	}
	rooms, err := cgroups.Plane("rooms", PlaneLimits{})
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"memory.max": "max", "cpu.max": "max 100000"} {
		if got := strings.Join(fields(t, filepath.Join(rooms.Path, file)), " "); got != want {
			t.Fatalf("rooms %s = %q, want %q", file, got, want)
		}
	}
	if err := media.Place(4242); err != nil {
		t.Fatal(err)
	}
	if got := fields(t, filepath.Join(media.Path, "cgroup.procs")); !slices.Equal(got, []string{"4242"}) {
		t.Fatalf("plane-media/cgroup.procs: %v", got)
	}
	if _, err := cgroups.Plane("../escape", PlaneLimits{}); err == nil {
		t.Fatal("a plane name with a path was accepted")
	}

	config, unit = fakeCgroupfs(t, "memory pids")
	cgroups, err = DetectCgroups(config)
	if err != nil {
		t.Fatal(err)
	}
	plane, err := cgroups.Plane("media", PlaneLimits{MemoryBytes: 1 << 30, CPUMillis: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(plane.Path, "cpu.max")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cpu.max written without the cpu controller: %v", err)
	}
	if got := fields(t, filepath.Join(unit, "cgroup.subtree_control")); !slices.Equal(got, []string{"+memory"}) {
		t.Fatalf("subtree_control: %v", got)
	}
}

func TestCgroupsWithoutDelegation(t *testing.T) {

	config, unit := fakeCgroupfs(t, "cpu memory")
	write(t, config.SelfCgroup, "12:memory:/system.slice/beam-worker.service\n1:name=systemd:/system.slice/beam-worker.service\n")
	if _, err := DetectCgroups(config); !errors.Is(err, ErrNoCgroupDelegation) || !strings.Contains(err.Error(), "unified") {
		t.Fatalf("cgroup v1: %v", err)
	}

	config, unit = fakeCgroupfs(t, "pids")
	if _, err := DetectCgroups(config); !errors.Is(err, ErrNoCgroupDelegation) || !strings.Contains(err.Error(), "not delegated") {
		t.Fatalf("no controllers: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unit, "node")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the node moved without delegation")
	}

	config, _ = fakeCgroupfs(t, "cpu memory")
	if err := os.Remove(filepath.Join(config.Root, "cgroup.controllers")); err != nil {
		t.Fatal(err)
	}
	if _, err := DetectCgroups(config); !errors.Is(err, ErrNoCgroupDelegation) {
		t.Fatalf("no cgroup2 mount: %v", err)
	}

	config, unit = fakeCgroupfs(t, "cpu memory")
	config.Delegated = func(string) (bool, error) { return false, nil }
	if _, err := DetectCgroups(config); !errors.Is(err, ErrNoCgroupDelegation) || !strings.Contains(err.Error(), "Delegate=") {
		t.Fatalf("not delegated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unit, "node")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the node moved in a group that is not delegated")
	}

	config, unit = fakeCgroupfs(t, "cpu memory", "300", "400")
	config.ParentOf = func(pid int) (int, error) {
		if pid == 300 {
			return os.Getpid(), nil
		}
		return 1, nil
	}
	if _, err := DetectCgroups(config); !errors.Is(err, ErrNoCgroupDelegation) || !strings.Contains(err.Error(), "process 400") {
		t.Fatalf("foreign process: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unit, "node")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the node moved a foreign process")
	}

	config, _ = fakeCgroupfs(t, "cpu memory", "500")
	config.ParentOf = func(pid int) (int, error) {
		if pid == 500 {
			return 499, nil
		}
		return os.Getpid(), nil
	}
	if _, err := DetectCgroups(config); err != nil {
		t.Fatalf("a grandchild of the node: %v", err)
	}

	if os.Geteuid() != 0 {
		config, unit = fakeCgroupfs(t, "cpu memory")
		if err := os.Chmod(unit, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(unit, 0o755)
		if _, err := DetectCgroups(config); !errors.Is(err, ErrNoCgroupDelegation) {
			t.Fatalf("read-only group: %v", err)
		}
	}
}

func TestHostPlacesThePlaneProcessesInTheirCgroups(t *testing.T) {
	config, unit := fakeCgroupfs(t, "cpu memory")
	cgroups, err := DetectCgroups(config)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	host, _, _ := operatorHost(t, dir, func(config *HostConfig) {
		config.Cgroups = cgroups
		config.Limits = map[string]PlaneLimits{"transfer": {MemoryBytes: 2 << 30, CPUMillis: 1500}}
	})
	for _, name := range []string{"transfer", "tunnels"} {
		status := hostStatus(t, host, name)
		path := filepath.Join(unit, "plane-"+name)
		if status.Cgroup != path || status.PID == 0 {
			t.Fatalf("%s: %+v", name, status)
		}
		if got := fields(t, filepath.Join(path, "cgroup.procs")); !slices.Equal(got, []string{strconv.Itoa(status.PID)}) {
			t.Fatalf("%s cgroup.procs %v, want its process %d", name, got, status.PID)
		}
	}
	if status := hostStatus(t, host, "transfer"); status.MemoryMax != 2<<30 || status.CPUMax != 1500 {
		t.Fatalf("transfer caps: %+v", status)
	}
	if got := strings.Join(fields(t, filepath.Join(unit, "plane-transfer", "cpu.max")), " "); got != "150000 100000" {
		t.Fatalf("transfer cpu.max %q", got)
	}
	if got := fields(t, filepath.Join(unit, "plane-tunnels", "memory.max")); !slices.Equal(got, []string{"max"}) {
		t.Fatalf("tunnels memory.max %v", got)
	}
	first := hostStatus(t, host, "transfer").PID
	if err := syscall.Kill(first, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the transfer plane restarts", func() bool {
		status := hostStatus(t, host, "transfer")
		return status.State == "ready" && status.PID != 0 && status.PID != first
	})
	second := hostStatus(t, host, "transfer").PID
	if got := fields(t, filepath.Join(unit, "plane-transfer", "cgroup.procs")); !slices.Equal(got, []string{strconv.Itoa(first), strconv.Itoa(second)}) {
		t.Fatalf("transfer cgroup.procs after a restart %v, want %d then %d", got, first, second)
	}
}
