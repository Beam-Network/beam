package measure

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

const nvidiaSMITimeout = 5 * time.Second

func nvidiaSMI(ctx context.Context, arguments ...string) ([][]string, bool) {
	binary, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return nil, false
	}
	queryContext, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
	defer cancel()
	output, err := exec.CommandContext(queryContext, binary, append(arguments, "--format=csv,noheader,nounits")...).Output()
	if err != nil {
		return nil, false
	}
	var rows [][]string
	for _, line := range strings.Split(string(output), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, ",")
		for index := range fields {
			fields[index] = strings.TrimSpace(fields[index])
		}
		rows = append(rows, fields)
	}
	return rows, true
}

func queryGPUs(ctx context.Context) ([]domain.GPUDevice, bool) {
	rows, ok := nvidiaSMI(ctx, "--query-gpu=index,name,memory.total")
	if !ok {
		return nil, false
	}
	var gpus []domain.GPUDevice
	for _, row := range rows {
		if len(row) < 3 || len(gpus) >= domain.MaxUsageGPUs {
			continue
		}
		index, err := strconv.Atoi(row[0])
		mebibytes, memoryErr := strconv.ParseInt(row[2], 10, 64)
		if err != nil || memoryErr != nil {
			continue
		}
		gpus = append(gpus, domain.GPUDevice{Index: index, Model: row[1], VRAMBytes: mebibytes << 20})
	}
	return gpus, true
}

func queryGPUUsage(ctx context.Context) []domain.GPUUsage {
	rows, ok := nvidiaSMI(ctx, "--query-gpu=index,memory.used,memory.total,utilization.gpu")
	if !ok {
		return nil
	}
	var usage []domain.GPUUsage
	for _, row := range rows {
		if len(row) < 4 || len(usage) >= domain.MaxUsageGPUs {
			continue
		}
		index, indexErr := strconv.Atoi(row[0])
		used, usedErr := strconv.ParseInt(row[1], 10, 64)
		total, totalErr := strconv.ParseInt(row[2], 10, 64)
		if indexErr != nil || usedErr != nil || totalErr != nil {
			continue
		}
		utilization, _ := strconv.ParseInt(row[3], 10, 64)
		usage = append(usage, domain.GPUUsage{Index: index, MemoryUsedBytes: used << 20, MemoryTotalBytes: total << 20,
			UtilizationPercent: max(0, min(utilization, 100))})
	}
	return usage
}

func queryProcessVRAM(ctx context.Context) map[int]int64 {
	rows, ok := nvidiaSMI(ctx, "--query-compute-apps=pid,used_memory")
	if !ok {
		return nil
	}
	byProcess := map[int]int64{}
	for _, row := range rows {
		if len(row) < 2 {
			continue
		}
		pid, pidErr := strconv.Atoi(row[0])
		used, usedErr := strconv.ParseInt(row[1], 10, 64)
		if pidErr != nil || usedErr != nil || pid <= 0 || used < 0 {
			continue
		}
		byProcess[pid] += used << 20
	}
	return byProcess
}

var cdiSpecGlobs = []string{"/etc/cdi/nvidia*.yaml", "/etc/cdi/nvidia*.json", "/var/run/cdi/nvidia*.yaml", "/var/run/cdi/nvidia*.json"}

func gpuEngineProblem(ctx context.Context, engine string) (string, bool) {
	if engine == "" {
		return "no container engine", true
	}
	checkContext, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
	defer cancel()
	version, err := exec.CommandContext(checkContext, engine, "--version").Output()
	if err != nil {
		return engine + " --version failed: " + err.Error(), false
	}
	if strings.Contains(strings.ToLower(filepath.Base(engine)+" "+string(version)), "podman") {
		return "Podman: GPU sandboxes need Docker with the NVIDIA container toolkit", true
	}
	output, err := exec.CommandContext(checkContext, engine, "info", "--format", "{{json .Runtimes}}").Output()
	if err != nil {
		return "docker info failed: " + err.Error(), false
	}
	var runtimes map[string]json.RawMessage
	if json.Unmarshal(output, &runtimes) != nil {
		return "docker info lists no runtimes", false
	}
	if _, ok := runtimes["nvidia"]; ok {
		return "", false
	}
	if _, err := exec.LookPath("nvidia-container-runtime-hook"); err == nil {
		return "", false
	}
	for _, pattern := range cdiSpecGlobs {
		if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
			return "", false
		}
	}
	return "Docker has no nvidia runtime, nvidia-container-runtime-hook or NVIDIA CDI specification (install the NVIDIA container toolkit)", true
}
