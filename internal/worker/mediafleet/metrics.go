package mediafleet

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func GPUUtilisation(ctx context.Context, devices []EncoderGPU) (gpu, encoder *float64) {
	if output, err := nvidiaSMI(ctx, "--query-gpu=index,utilization.gpu,utilization.encoder", "--format=csv,noheader,nounits"); err == nil {
		return parseGPUUtilisation(output, devices)
	}

	output, err := nvidiaSMI(ctx, "--query-gpu=index,utilization.gpu", "--format=csv,noheader,nounits")
	if err != nil {
		return nil, nil
	}
	return parseGPUUtilisation(output, devices)
}

func parseGPUUtilisation(output []byte, devices []EncoderGPU) (gpu, encoder *float64) {
	var gpuSum, encoderSum float64
	var gpuCount, encoderCount int
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Split(line, ",")
		device, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil || len(fields) < 2 ||
			(devices != nil && !slices.ContainsFunc(devices, func(gpu EncoderGPU) bool { return gpu.Index == device })) {
			continue
		}
		if value, ok := utilisationRatio(fields[1]); ok {
			gpuSum, gpuCount = gpuSum+value, gpuCount+1
		}
		if len(fields) > 2 {
			if value, ok := utilisationRatio(fields[2]); ok {
				encoderSum, encoderCount = encoderSum+value, encoderCount+1
			}
		}
	}
	return meanOf(gpuSum, gpuCount), meanOf(encoderSum, encoderCount)
}

func utilisationRatio(field string) (float64, bool) {
	percent, err := strconv.ParseFloat(strings.TrimSpace(field), 64)
	if err != nil || percent != percent {
		return 0, false
	}
	return min(1, max(0, percent/100)), true
}

func meanOf(sum float64, count int) *float64 {
	if count == 0 {
		return nil
	}
	mean := sum / float64(count)
	return &mean
}

func planeMemory(proc, cgroup string) (used, limit *int64) {
	return groupResidentBytes(proc), cgroupMemoryLimit(proc, cgroup)
}

func groupResidentBytes(proc string) *int64 {
	self, err := os.ReadFile(filepath.Join(proc, "self", "stat"))
	if err != nil {
		return nil
	}
	group, _, ok := statGroupPages(self)
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil
	}
	page := int64(os.Getpagesize())
	var total int64
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(proc, entry.Name(), "stat"))
		if err != nil {
			continue
		}
		if member, pages, ok := statGroupPages(stat); ok && member == group {
			total += pages * page
		}
	}
	return &total
}

func statGroupPages(stat []byte) (group, pages int64, ok bool) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 22 {
		return 0, 0, false
	}
	group, groupErr := strconv.ParseInt(fields[2], 10, 64)
	pages, pagesErr := strconv.ParseInt(fields[21], 10, 64)
	return group, pages, groupErr == nil && pagesErr == nil
}

func cgroupMemoryLimit(proc, cgroup string) *int64 {
	membership, err := os.ReadFile(filepath.Join(proc, "self", "cgroup"))
	if err != nil {
		return nil
	}
	path, found := "", false
	for _, line := range strings.Split(string(membership), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			path, found = rest, true
		}
	}
	if !found {
		return nil
	}
	var limit *int64
	for dir := filepath.Clean("/" + path); ; dir = filepath.Dir(dir) {
		if raw, err := os.ReadFile(filepath.Join(cgroup, dir, "memory.max")); err == nil {
			if value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && (limit == nil || value < *limit) {
				limit = &value
			}
		}
		if dir == "/" {
			return limit
		}
	}
}
