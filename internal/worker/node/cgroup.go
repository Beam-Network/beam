package node

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	DefaultCgroupRoot = "/sys/fs/cgroup"

	nodeCgroup = "node"

	planeCgroupPrefix = "plane-"

	cpuPeriod = 100000
)

var ErrNoCgroupDelegation = errors.New("no delegated cgroup v2 subtree")

type CgroupConfig struct {
	Root string

	SelfCgroup string

	Delegated func(dir string) (bool, error)

	ParentOf func(pid int) (int, error)
}

const delegationAttempts = 5

type Cgroups struct {
	dir string

	controllers []string
}

func DetectCgroups(config CgroupConfig) (*Cgroups, error) {
	root, self := config.Root, config.SelfCgroup
	if root == "" {
		if goruntime.GOOS != "linux" {
			return nil, fmt.Errorf("%w: cgroups are Linux only", ErrNoCgroupDelegation)
		}
		root = DefaultCgroupRoot
	}
	if self == "" {
		self = "/proc/self/cgroup"
	}
	path, err := unifiedCgroupPath(self)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		return nil, fmt.Errorf("%w: %s is not a cgroup v2 mount", ErrNoCgroupDelegation, root)
	}
	dir := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "/")))
	available, err := readFields(filepath.Join(dir, "cgroup.controllers"))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoCgroupDelegation, err)
	}
	var controllers []string
	for _, controller := range []string{"memory", "cpu"} {
		if slices.Contains(available, controller) {
			controllers = append(controllers, controller)
		}
	}
	if len(controllers) == 0 {
		return nil, fmt.Errorf("%w: the memory and cpu controllers are not delegated to %s", ErrNoCgroupDelegation, dir)
	}
	delegated := config.Delegated
	if delegated == nil {
		delegated = delegatedByXattr
	}
	if ok, err := delegated(dir); err != nil || !ok {
		why := "the service manager did not delegate it (systemd Delegate=, which marks it trusted.delegate)"
		if err != nil {
			why = err.Error()
		}
		return nil, fmt.Errorf("%w: %s: %s", ErrNoCgroupDelegation, dir, why)
	}
	parentOf := config.ParentOf
	if parentOf == nil {
		parentOf = procParent
	}
	nodeDir := filepath.Join(dir, nodeCgroup)
	enable := make([]string, 0, len(controllers))
	for _, controller := range controllers {
		enable = append(enable, "+"+controller)
	}
	for attempt := 1; ; attempt++ {

		if err := checkOwnProcesses(dir, parentOf); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNoCgroupDelegation, err)
		}
		if err := os.MkdirAll(nodeDir, 0o755); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNoCgroupDelegation, err)
		}
		if err := enterNodeCgroup(dir, nodeDir); err != nil {
			return nil, fmt.Errorf("%w: move the node into %s: %v", ErrNoCgroupDelegation, nodeDir, err)
		}
		err := writeCgroupFile(filepath.Join(dir, "cgroup.subtree_control"), strings.Join(enable, " "))
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EBUSY) || attempt == delegationAttempts {
			return nil, fmt.Errorf("%w: enable %s for the planes: %v", ErrNoCgroupDelegation, strings.Join(controllers, ","), err)
		}

	}
	return &Cgroups{dir: dir, controllers: controllers}, nil
}

func checkOwnProcesses(dir string, parentOf func(int) (int, error)) error {
	pids, err := readFields(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return err
	}
	self := os.Getpid()
	for _, field := range pids {
		pid, err := strconv.Atoi(field)
		if err != nil || pid == self {
			continue
		}
		descendant := false
		for current, hops := pid, 0; current > 1 && hops < 64; hops++ {
			parent, err := parentOf(current)
			if err != nil {
				break
			}
			if parent == self {
				descendant = true
				break
			}
			current = parent
		}
		if !descendant {
			return fmt.Errorf("%s holds process %d, which the Worker did not start: run the Worker in a unit of its own (systemd Delegate=)", dir, pid)
		}
	}
	return nil
}

func procParent(pid int) (int, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}

	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, fmt.Errorf("unexpected /proc/%d/stat", pid)
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected /proc/%d/stat", pid)
	}
	return strconv.Atoi(fields[1])
}

func (c *Cgroups) Dir() string { return c.dir }

func (c *Cgroups) Controllers() []string { return slices.Clone(c.controllers) }

type PlaneLimits struct {
	MemoryBytes int64
	CPUMillis   int64
}

type PlaneCgroup struct {
	Path   string
	Limits PlaneLimits
}

func (c *Cgroups) Plane(name string, limits PlaneLimits) (*PlaneCgroup, error) {
	if name == "" || strings.ContainsAny(name, `/\.`) {
		return nil, fmt.Errorf("invalid plane name %q for a cgroup", name)
	}
	dir := filepath.Join(c.dir, planeCgroupPrefix+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("the %s plane's cgroup: %w", name, err)
	}
	if slices.Contains(c.controllers, "memory") {
		memory := "max"
		if limits.MemoryBytes > 0 {
			memory = strconv.FormatInt(limits.MemoryBytes, 10)
		}
		if err := writeCgroupFile(filepath.Join(dir, "memory.max"), memory); err != nil {
			return nil, fmt.Errorf("the %s plane's memory.max: %w", name, err)
		}

		_ = writeCgroupFile(filepath.Join(dir, "memory.oom.group"), "1")
	}
	if slices.Contains(c.controllers, "cpu") {
		quota := "max"
		if limits.CPUMillis > 0 {
			quota = strconv.FormatInt(limits.CPUMillis*cpuPeriod/1000, 10)
		}
		if err := writeCgroupFile(filepath.Join(dir, "cpu.max"), quota+" "+strconv.Itoa(cpuPeriod)); err != nil {
			return nil, fmt.Errorf("the %s plane's cpu.max: %w", name, err)
		}
	}
	return &PlaneCgroup{Path: dir, Limits: limits}, nil
}

func (p *PlaneCgroup) Place(pid int) error {
	return writeCgroupFile(filepath.Join(p.Path, "cgroup.procs"), strconv.Itoa(pid))
}

func unifiedCgroupPath(selfCgroup string) (string, error) {
	file, err := os.Open(selfCgroup)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoCgroupDelegation, err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if path, ok := strings.CutPrefix(scanner.Text(), "0::"); ok {
			return path, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoCgroupDelegation, err)
	}
	return "", fmt.Errorf("%w: the node is not in a cgroup v2 (unified) hierarchy", ErrNoCgroupDelegation)
}

func enterNodeCgroup(dir, nodeDir string) error {
	pids, err := readFields(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return err
	}
	self := strconv.Itoa(os.Getpid())
	if !slices.Contains(pids, self) {
		pids = append(pids, self)
	}
	for _, pid := range pids {
		if err := writeCgroupFile(filepath.Join(nodeDir, "cgroup.procs"), pid); err != nil && pid == self {

			return err
		}
	}
	return nil
}

func readFields(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(data)), nil
}

func writeCgroupFile(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = file.WriteString(value + "\n")
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}
