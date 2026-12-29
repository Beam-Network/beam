//go:build linux

package measure

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func Supported() bool {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return false
	}

	_, err := os.ReadFile(filepath.Join(cgroupRoot, "memory.pressure"))
	return err == nil
}

func detectHost(ctx context.Context, scratchRoot string) (*Host, error) {
	memory, err := readMeminfo()
	if err != nil {
		return nil, err
	}
	if memory.total <= 0 {
		return nil, errors.New("/proc/meminfo has no MemTotal")
	}
	cpus, err := hostCPUs()
	if err != nil {
		return nil, err
	}

	allowed := ownCPUSetCount()
	if allowed <= 0 {
		var set unix.CPUSet
		if unix.SchedGetaffinity(0, &set) == nil {
			allowed = int64(set.Count())
		}
	}
	if allowed > 0 {
		cpus = min(cpus, allowed)
	}
	host := &Host{CPUs: cpus, MemoryBytes: memory.total}

	memoryLimit, cpuLimit := ownCgroupLimits()
	if memoryLimit > 0 {
		host.MemoryBytes = min(host.MemoryBytes, memoryLimit)
	}
	host.CPULimitMillis = cpuLimit
	host.ScratchFreeBytes, host.ScratchTotalBytes, err = filesystemSpace(scratchRoot)
	if err != nil {
		return nil, err
	}
	return host, nil
}

func probeGPUs(ctx context.Context, engine string) *GPUProbe {
	gpus, probed := queryGPUs(ctx)
	probe := &GPUProbe{GPUs: gpus, Probed: probed}
	if probed && len(gpus) > 0 {
		probe.Unusable, probe.UnusableCertain = gpuEngineProblem(ctx, engine)
	}
	return probe
}

var hostLock *os.File

const sharedLockDirectory = "/run/beam-worker"

func LockHost() (bool, string, error) {
	var lastErr error
	for index, directory := range lockDirectories() {
		if index == 0 {
			if err := os.MkdirAll(directory, 0o755); err == nil {

				_ = os.Chmod(directory, 0o1777)
			}
		} else if err := os.MkdirAll(directory, 0o700); err != nil {
			lastErr = err
			continue
		} else if err := ownedByCurrentUser(directory); err != nil {
			lastErr = err
			continue
		}
		path := filepath.Join(directory, "capacity.lock")
		file, err := openLockFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = file.Close()
			if errors.Is(err, unix.EWOULDBLOCK) {
				return false, path, nil
			}
			lastErr = err
			continue
		}
		hostLock = file
		return true, path, nil
	}
	return false, "", lastErr
}

func ReleaseHost() {
	if hostLock != nil {
		_ = hostLock.Close()
		hostLock = nil
	}
}

func openLockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err == nil {
		_ = file.Chmod(0o666)
		return file, nil
	}
	if errors.Is(err, os.ErrPermission) {
		return os.OpenFile(path, os.O_RDONLY, 0)
	}
	return nil, err
}

func ownedByCurrentUser(directory string) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(stat.Uid) != os.Getuid() {
		return errors.New(directory + " is not a directory owned by this user")
	}
	return nil
}

func lockDirectories() []string {
	directories := []string{sharedLockDirectory}
	if runtimeDirectory := os.Getenv("XDG_RUNTIME_DIR"); runtimeDirectory != "" {
		directories = append(directories, filepath.Join(runtimeDirectory, "beam-worker"))
	}
	return append(directories, filepath.Join(os.TempDir(), "beam-worker-"+strconv.Itoa(os.Getuid())))
}

func filesystemSpace(path string) (int64, int64, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return 0, 0, err
	}
	for {
		var stat unix.Statfs_t
		err := unix.Statfs(absolute, &stat)
		if err == nil {
			return int64(stat.Bavail) * int64(stat.Bsize), int64(stat.Blocks) * int64(stat.Bsize), nil
		}
		parent := filepath.Dir(absolute)
		if !errors.Is(err, unix.ENOENT) || parent == absolute {
			return 0, 0, err
		}
		absolute = parent
	}
}
