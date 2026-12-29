package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/resources/measure"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type capacityFlags struct {
	cpuMillis, memoryBytes, scratchBytes, gpuCount, gpuVRAMBytes *int64
	gpuAuto                                                      bool
	gpuModel                                                     *string

	mediaGPUs []int
}

func parseGPUCount(value string) (bool, int64, error) {
	value = strings.TrimSpace(value)
	if value == "auto" {
		return true, 0, nil
	}
	count, err := strconv.ParseInt(value, 10, 64)
	if err != nil || count < 0 || count > 64 {
		return false, 0, fmt.Errorf("--gpu-count must be auto or 0..64, not %q", value)
	}
	return false, count, nil
}

func gpuCountDefault() string {
	value := strings.TrimSpace(os.Getenv("BEAM_GPU_COUNT"))
	if _, err := strconv.Atoi(value); err == nil || value == "auto" {
		return value
	}
	return "0"
}

func capacityDetectionDefault() bool {
	value := strings.TrimSpace(os.Getenv("BEAM_CAPACITY_DETECTION"))
	if value == "" {
		return true
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		log.Printf("capacity: BEAM_CAPACITY_DETECTION=%q is not a boolean; detection stays on", value)
		return true
	}
	return enabled
}

var capacityEnvironment = map[string]struct {
	variable string
	valid    func(string) bool
}{
	"cpu-millis":     {"BEAM_CPU_MILLIS", func(value string) bool { _, err := strconv.Atoi(value); return err == nil }},
	"gpu-count":      {"BEAM_GPU_COUNT", func(value string) bool { _, _, err := parseGPUCount(value); return err == nil }},
	"gpu-model":      {"BEAM_GPU_MODEL", func(string) bool { return true }},
	"gpu-vram-bytes": {"BEAM_GPU_VRAM_BYTES", func(value string) bool { _, err := strconv.Atoi(value); return err == nil }},
}

func declareCapacity(flags *flag.FlagSet, detection, runSeats bool, scratchRoot, engine string, values capacityFlags, fixed domain.Resources) (domain.Resources, *domain.DeclaredCapacity) {
	set := map[string]bool{}
	flags.Visit(func(defined *flag.Flag) { set[defined.Name] = true })
	for name, environment := range capacityEnvironment {
		if value := strings.TrimSpace(os.Getenv(environment.variable)); value != "" && environment.valid(value) {
			set[name] = true
		}
	}
	chosen := func(name string, value *int64) *int64 {
		if set[name] {
			return value
		}
		return nil
	}
	operator := measure.Flags{
		CPUMillis: chosen("cpu-millis", values.cpuMillis), MemoryBytes: chosen("memory-bytes", values.memoryBytes),
		ScratchBytes: chosen("scratch-bytes", values.scratchBytes), GPUCount: chosen("gpu-count", values.gpuCount),
		GPUAuto: values.gpuAuto, GPUVRAMBytes: chosen("gpu-vram-bytes", values.gpuVRAMBytes),
		MediaGPUs: values.mediaGPUs,
	}
	if set["gpu-model"] {
		operator.GPUModel = strings.TrimSpace(*values.gpuModel)
	}

	defaults := fixed
	defaults.CPUMillis, defaults.MemoryBytes, defaults.ScratchBytes = *values.cpuMillis, *values.memoryBytes, *values.scratchBytes
	defaults.GPUCount, defaults.GPUModel, defaults.GPUVRAMBytes = *values.gpuCount, strings.TrimSpace(*values.gpuModel), *values.gpuVRAMBytes

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var host *measure.Host

	flagged := operator.CPUMillis != nil && operator.MemoryBytes != nil
	if detection && runSeats && flagged {
		log.Printf("capacity: --cpu-millis and --memory-bytes are set; this Worker keeps its capacity flags and does not detect the host")
	}
	if detection && runSeats && !flagged && measure.Supported() {
		locked, path, err := measure.LockHost()
		switch {
		case err != nil:
			log.Printf("capacity: cannot take the host-wide capacity lock (%v); keeping the capacity flags", err)
		case !locked:
			log.Printf("capacity: another Worker on this host holds %s; this Worker does not detect the host and keeps its capacity flags", path)
		default:
			detected, err := measure.Detect(ctx, scratchRoot)
			if err != nil || detected == nil {
				log.Printf("capacity: detection failed, keeping the capacity flags: %v", err)
				measure.ReleaseHost()
			}
			host = detected
		}
	}
	var gpus *measure.GPUProbe
	if values.gpuAuto || (host != nil && operator.GPUCount != nil && *operator.GPUCount > 0) {
		gpus = measure.ProbeGPUs(ctx, engine)
	}
	now := time.Now()
	resources, declared := measure.Declare(host, gpus, operator, defaults, now, log.Printf)
	if declared == nil && runSeats && measure.Supported() {

		described, err := measure.Detect(ctx, scratchRoot)
		if err != nil {
			log.Printf("capacity: cannot read the host for the declared capacity: %v", err)
		}
		declared = measure.FlagsDeclared(resources, described, gpus, operator, now)
		return resources, declared
	}
	if declared != nil {
		log.Printf("capacity: detected %d CPU millicores, %d MiB memory, %d MiB free scratch; declared cpu_millis=%d memory_bytes=%d scratch_bytes=%d gpu_count=%d",
			declared.Host.CPUMillis, declared.Host.MemoryBytes>>20, declared.Host.ScratchBytes>>20,
			resources.CPUMillis, resources.MemoryBytes, resources.ScratchBytes, resources.GPUCount)
	}
	return resources, declared
}

func measuredWorkloads(store runtime.Store) func() []measure.Workload {
	return func() []measure.Workload {
		var workloads []measure.Workload
		cutoff := time.Now().Add(-5 * time.Minute)
		for _, record := range store.List() {
			switch record.State {
			case domain.StateCommitted, domain.StateStarting, domain.StateRunning:
				workloads = append(workloads, computehost.MeasuredWorkload(record.Spec, false))
			case domain.StateCompleted, domain.StateFailed, domain.StateCancelled, domain.StateExpired, domain.StateReceiptCommitted:
				if record.UpdatedAt.After(cutoff) {
					workloads = append(workloads, computehost.MeasuredWorkload(record.Spec, true))
				}
			}
		}
		return workloads
	}
}
