package modelserve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Compute struct {
	CPUCores    int          `json:"cpuCores"`
	CPUModel    string       `json:"cpuModel,omitempty"`
	MemoryMiB   int64        `json:"memoryMiB"`
	FreeDiskMiB int64        `json:"freeDiskMiB,omitempty"`
	Platform    string       `json:"platform"`
	GPUs        []ComputeGPU `json:"gpus"`
}

type ComputeGPU struct {
	Kind          string `json:"kind"`
	Model         string `json:"model"`
	MemoryMiB     int64  `json:"memoryMiB"`
	UnifiedMemory bool   `json:"unifiedMemory"`
	Cores         int    `json:"cores,omitempty"`
	Count         int    `json:"count,omitempty"`
}

type ComputeProbe struct {
	diskPath string
	mu       sync.Mutex
	static   *Compute
	at       time.Time
}

func NewComputeProbe(diskPath string) *ComputeProbe { return &ComputeProbe{diskPath: diskPath} }

func (probe *ComputeProbe) Snapshot() Compute {
	probe.mu.Lock()
	if probe.static == nil || time.Since(probe.at) > 10*time.Minute {
		static := probeStatic()
		probe.static, probe.at = &static, time.Now()
	}
	compute := *probe.static

	compute.GPUs = append([]ComputeGPU{}, probe.static.GPUs...)
	probe.mu.Unlock()
	if probe.diskPath != "" {
		_ = os.MkdirAll(probe.diskPath, 0o700)
		if free, err := freeBytes(probe.diskPath); err == nil {
			compute.FreeDiskMiB = free >> 20
		}
	}
	return compute
}

func (probe *ComputeProbe) Map() map[string]any {
	data, _ := json.Marshal(probe.Snapshot())
	var value map[string]any
	_ = json.Unmarshal(data, &value)
	return value
}

func probeStatic() Compute {
	compute := Compute{CPUCores: runtime.NumCPU(), Platform: hostPlatform(), GPUs: []ComputeGPU{}}
	compute.MemoryMiB = int64(totalMemory() >> 20)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if runtime.GOOS == "darwin" {
		if output, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			compute.CPUModel = strings.TrimSpace(string(output))
		}
		if output, err := exec.CommandContext(ctx, "/usr/sbin/system_profiler", "SPDisplaysDataType", "-json").Output(); err == nil {
			compute.GPUs = append(compute.GPUs, parseAppleGPUs(output, compute.MemoryMiB)...)
		}
	}
	if path, err := exec.LookPath("nvidia-smi"); err == nil {
		if output, err := exec.CommandContext(ctx, path, "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output(); err == nil {
			compute.GPUs = append(compute.GPUs, parseNvidiaGPUs(output)...)
		}
	}
	return compute
}

func parseAppleGPUs(output []byte, memoryMiB int64) []ComputeGPU {
	var report struct {
		Displays []struct {
			Model  string `json:"sppci_model"`
			Name   string `json:"_name"`
			Cores  string `json:"sppci_cores"`
			Vendor string `json:"spdisplays_vendor"`
			Metal  string `json:"spdisplays_mtlgpufamilysupport"`
		} `json:"SPDisplaysDataType"`
	}
	if json.Unmarshal(output, &report) != nil {
		return nil
	}
	gpus := []ComputeGPU{}
	for _, display := range report.Displays {
		model := firstNonEmpty(display.Model, display.Name)
		if model == "" {
			continue
		}
		cores, _ := strconv.Atoi(strings.TrimSpace(display.Cores))
		apple := strings.Contains(strings.ToLower(display.Vendor), "apple") || strings.HasPrefix(model, "Apple")
		if !apple {
			continue
		}
		gpus = append(gpus, ComputeGPU{Kind: "apple-metal", Model: model, MemoryMiB: memoryMiB, UnifiedMemory: true, Cores: cores})
	}
	return gpus
}

func parseNvidiaGPUs(output []byte) []ComputeGPU {
	gpus := []ComputeGPU{}
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		name, memory, found := strings.Cut(scanner.Text(), ",")
		if !found {
			continue
		}
		mib, err := strconv.ParseInt(strings.TrimSpace(memory), 10, 64)
		name = strings.TrimSpace(name)
		if err != nil || name == "" {
			continue
		}
		merged := false
		for index := range gpus {
			if gpus[index].Model == name && gpus[index].MemoryMiB == mib {
				gpus[index].Count++
				merged = true
			}
		}
		if !merged {
			gpus = append(gpus, ComputeGPU{Kind: "nvidia", Model: name, MemoryMiB: mib, Count: 1})
		}
	}
	return gpus
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
