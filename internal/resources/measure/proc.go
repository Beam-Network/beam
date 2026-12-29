package measure

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

var (
	procRoot   = "/proc"
	cgroupRoot = "/sys/fs/cgroup"
)

type meminfo struct{ total, available int64 }

func readMeminfo() (meminfo, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return meminfo{}, err
	}
	var info meminfo
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			info.total = value << 10
		case "MemAvailable:":
			info.available = value << 10
		}
	}
	return info, nil
}

type cpuTimes struct{ busy, total uint64 }

func readCPUStat() (cpuTimes, int64, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, "stat"))
	if err != nil {
		return cpuTimes{}, 0, err
	}
	var times cpuTimes
	var cpus int64
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		if fields[0] != "cpu" {
			cpus++
			continue
		}

		var values [8]uint64
		for index := range values {
			if index+1 < len(fields) {
				values[index], _ = strconv.ParseUint(fields[index+1], 10, 64)
			}
		}
		for _, value := range values {
			times.total += value
		}
		times.busy = times.total - values[3] - values[4]
		found = true
	}
	if !found {
		return cpuTimes{}, 0, errors.New("/proc/stat has no cpu line")
	}
	return times, cpus, nil
}

func hostCPUs() (int64, error) {
	_, cpus, err := readCPUStat()
	if err != nil {
		return 0, err
	}
	if cpus <= 0 {
		return 0, errors.New("/proc/stat lists no CPU")
	}
	return cpus, nil
}

func readOOMKills() (int64, bool) {
	if data, err := os.ReadFile(filepath.Join(cgroupRoot, "memory.events")); err == nil {
		return keyedValue(data, "oom_kill")
	}
	data, err := os.ReadFile(filepath.Join(procRoot, "vmstat"))
	if err != nil {
		return 0, false
	}
	return keyedValue(data, "oom_kill")
}

func readPressure() *domain.Pressure {
	var pressure domain.Pressure
	for _, entry := range []struct {
		name  string
		stall *domain.PressureStall
	}{{"memory", &pressure.Memory}, {"cpu", &pressure.CPU}, {"io", &pressure.IO}} {
		data, err := os.ReadFile(filepath.Join(cgroupRoot, entry.name+".pressure"))
		if err != nil {
			return nil
		}
		*entry.stall = parsePressure(data)
	}
	return &pressure
}

func parsePressure(data []byte) domain.PressureStall {
	var stall domain.PressureStall
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var avg10, avg60 float64
		for _, field := range fields[1:] {
			key, value, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			parsed, err := strconv.ParseFloat(value, 64)
			if err != nil {
				continue
			}
			switch key {
			case "avg10":
				avg10 = clampPercent(parsed)
			case "avg60":
				avg60 = clampPercent(parsed)
			}
		}
		switch fields[0] {
		case "some":
			stall.SomeAvg10, stall.SomeAvg60 = avg10, avg60
		case "full":
			stall.FullAvg10, stall.FullAvg60 = avg10, avg60
		}
	}
	return stall
}

func clampPercent(value float64) float64 {
	if value != value || value < 0 {
		return 0
	}
	return min(value, 100)
}

func processCgroup(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		directory := filepath.Join(cgroupRoot, filepath.Clean("/"+path))
		if _, err := os.Stat(filepath.Join(directory, "memory.current")); err != nil {
			return "", fmt.Errorf("cgroup %s: %w", path, err)
		}
		return directory, nil
	}
	return "", fmt.Errorf("process %d has no cgroup v2 path", pid)
}

func ownCgroupLimits() (int64, int64) {
	directory, ok := ownCgroupDirectory()
	if !ok {
		return 0, 0
	}
	var memoryLimit, cpuLimit int64
	for {
		if value, err := readInt(filepath.Join(directory, "memory.max")); err == nil && value > 0 {
			if memoryLimit == 0 || value < memoryLimit {
				memoryLimit = value
			}
		}
		if value := readCPUMax(filepath.Join(directory, "cpu.max")); value > 0 {
			if cpuLimit == 0 || value < cpuLimit {
				cpuLimit = value
			}
		}
		if directory == cgroupRoot || !strings.HasPrefix(directory, cgroupRoot) {
			break
		}
		directory = filepath.Dir(directory)
	}
	return memoryLimit, cpuLimit
}

func ownCgroupDirectory() (string, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, "self", "cgroup"))
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join(cgroupRoot, filepath.Clean("/"+path)), true
		}
	}
	return "", false
}

func ownCPUSetCount() int64 {
	directory, ok := ownCgroupDirectory()
	if !ok {
		return 0
	}
	data, err := os.ReadFile(filepath.Join(directory, "cpuset.cpus.effective"))
	if err != nil {
		return 0
	}
	return countCPUList(strings.TrimSpace(string(data)))
}

func countCPUList(list string) int64 {
	var count int64
	for _, part := range strings.Split(list, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		low, high, isRange := strings.Cut(part, "-")
		first, err := strconv.ParseInt(low, 10, 64)
		if err != nil {
			return 0
		}
		last := first
		if isRange {
			if last, err = strconv.ParseInt(high, 10, 64); err != nil || last < first {
				return 0
			}
		}
		count += last - first + 1
	}
	return count
}

func readCPUMax(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 || fields[0] == "max" {
		return 0
	}
	quota, quotaErr := strconv.ParseInt(fields[0], 10, 64)
	period, periodErr := strconv.ParseInt(fields[1], 10, 64)
	if quotaErr != nil || periodErr != nil || quota <= 0 || period <= 0 {
		return 0
	}
	return quota * 1000 / period
}

type cgroupSample struct {
	memoryCurrent, memoryPeak, memoryLimit, inactiveFile int64
	cpuUsage, cpuThrottled, cpuThrottledPeriods          int64
	oomKills                                             int64

	limitOOMs int64
}

func readCgroup(directory string) (cgroupSample, error) {
	var sample cgroupSample
	current, err := readInt(filepath.Join(directory, "memory.current"))
	if err != nil {
		return sample, err
	}
	sample.memoryCurrent = current

	sample.memoryPeak, _ = readInt(filepath.Join(directory, "memory.peak"))
	sample.memoryLimit, _ = readInt(filepath.Join(directory, "memory.max"))
	if data, err := os.ReadFile(filepath.Join(directory, "memory.stat")); err == nil {
		sample.inactiveFile, _ = keyedValue(data, "inactive_file")
	}
	if data, err := os.ReadFile(filepath.Join(directory, "memory.events")); err == nil {
		sample.oomKills, _ = keyedValue(data, "oom_kill")
		sample.limitOOMs, _ = keyedValue(data, "oom")
	}
	if data, err := os.ReadFile(filepath.Join(directory, "cpu.stat")); err == nil {
		sample.cpuUsage, _ = keyedValue(data, "usage_usec")
		sample.cpuThrottled, _ = keyedValue(data, "throttled_usec")
		sample.cpuThrottledPeriods, _ = keyedValue(data, "nr_throttled")
	}
	return sample, nil
}

func (s cgroupSample) workingSet() int64 {
	if s.inactiveFile > 0 && s.inactiveFile < s.memoryCurrent {
		return s.memoryCurrent - s.inactiveFile
	}
	return s.memoryCurrent
}

func readInt(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(data))
	if text == "max" {
		return 0, nil
	}
	return strconv.ParseInt(text, 10, 64)
}

func keyedValue(data []byte, key string) (int64, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		name, value, ok := strings.Cut(scanner.Text(), " ")
		if !ok || name != key {
			continue
		}
		parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	}
	return 0, false
}
