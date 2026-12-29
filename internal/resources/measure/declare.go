package measure

import (
	"context"
	"os/exec"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	reserveShare         = 0.05
	minimumMemoryReserve = 1 << 30

	maximumScratchShare = 0.5
)

type Host struct {
	CPUs           int64
	CPULimitMillis int64

	MemoryBytes int64

	ScratchFreeBytes  int64
	ScratchTotalBytes int64
}

type GPUProbe struct {
	GPUs []domain.GPUDevice

	Probed bool

	Unusable        string
	UnusableCertain bool
}

type Flags struct {
	CPUMillis    *int64
	MemoryBytes  *int64
	ScratchBytes *int64
	GPUCount     *int64
	GPUAuto      bool
	GPUModel     string
	GPUVRAMBytes *int64

	MediaGPUs []int
}

func FilesystemSpace(path string) (free, total int64, err error) {
	return filesystemSpace(path)
}

func Detect(ctx context.Context, scratchRoot string) (*Host, error) {
	if !Supported() {
		return nil, nil
	}
	return detectHost(ctx, scratchRoot)
}

func ProbeGPUs(ctx context.Context, engine string) *GPUProbe {
	return probeGPUs(ctx, engine)
}

func Declare(host *Host, gpus *GPUProbe, flags Flags, defaults domain.Resources, now time.Time, logf func(string, ...any)) (domain.Resources, *domain.DeclaredCapacity) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	configured := defaults
	set := func(target *int64, flag *int64) {
		if flag != nil {
			*target = *flag
		}
	}
	set(&configured.CPUMillis, flags.CPUMillis)
	set(&configured.MemoryBytes, flags.MemoryBytes)
	set(&configured.ScratchBytes, flags.ScratchBytes)
	set(&configured.GPUCount, flags.GPUCount)
	set(&configured.GPUVRAMBytes, flags.GPUVRAMBytes)
	if flags.GPUModel != "" {
		configured.GPUModel = flags.GPUModel
	}
	if flags.GPUAuto {
		configured.GPUCount = 0
	}
	var capped, clamped []string
	declareGPUs(&configured, gpus, flags, &capped, &clamped, logf)
	if host == nil {
		return configured, nil
	}

	hostResources := describeHost(host, gpus)
	hostCPU := hostResources.CPUMillis
	reserve := domain.Resources{
		MemoryBytes:  min(max(ceilShare(host.MemoryBytes), minimumMemoryReserve), host.MemoryBytes/2),
		ScratchBytes: min(ceilShare(host.ScratchTotalBytes), host.ScratchFreeBytes),
	}
	detected := domain.Resources{
		CPUMillis:    hostCPU,
		MemoryBytes:  max(0, host.MemoryBytes-reserve.MemoryBytes),
		ScratchBytes: max(0, min(host.ScratchFreeBytes-reserve.ScratchBytes, int64(float64(host.ScratchTotalBytes)*maximumScratchShare))),
	}
	resources := configured
	declare := func(name string, flag *int64, detectedValue, hostValue int64, target *int64) {
		if flag == nil {
			*target = detectedValue
			return
		}
		capped = append(capped, name)
		if *flag > hostValue {
			logf("capacity: --%s %d is above what the host has (%d); using %d", flagName(name), *flag, hostValue, hostValue)
			clamped = append(clamped, name)
			*target = hostValue
			return
		}
		*target = *flag
	}
	declare("cpu_millis", flags.CPUMillis, detected.CPUMillis, hostCPU, &resources.CPUMillis)
	declare("memory_bytes", flags.MemoryBytes, detected.MemoryBytes, host.MemoryBytes, &resources.MemoryBytes)

	declare("scratch_bytes", flags.ScratchBytes, detected.ScratchBytes, host.ScratchTotalBytes, &resources.ScratchBytes)

	declared := &domain.DeclaredCapacity{Resources: resources, Source: domain.DeclaredDetected, Host: hostResources,
		Reserve: reserve, Capped: capped, Clamped: clamped, DetectedAt: now.UTC()}
	if gpus != nil {
		declared.GPUs = gpus.GPUs
	}
	return resources, declared
}

func FlagsDeclared(resources domain.Resources, host *Host, gpus *GPUProbe, flags Flags, now time.Time) *domain.DeclaredCapacity {
	declared := &domain.DeclaredCapacity{Resources: resources, Source: domain.DeclaredFlags, DetectedAt: now.UTC()}
	if host != nil {
		declared.Host = describeHost(host, gpus)
	}
	if gpus != nil {
		declared.GPUs = gpus.GPUs
	}
	for _, flag := range []struct {
		name string
		set  bool
	}{{"cpu_millis", flags.CPUMillis != nil}, {"memory_bytes", flags.MemoryBytes != nil},
		{"scratch_bytes", flags.ScratchBytes != nil}, {"gpu_count", flags.GPUCount != nil || flags.GPUAuto}} {
		if flag.set {
			declared.Capped = append(declared.Capped, flag.name)
		}
	}
	return declared
}

func describeHost(host *Host, gpus *GPUProbe) domain.Resources {
	cpu := host.CPUs * 1000
	if host.CPULimitMillis > 0 {
		cpu = min(cpu, host.CPULimitMillis)
	}
	described := domain.Resources{CPUMillis: cpu, MemoryBytes: host.MemoryBytes, ScratchBytes: host.ScratchFreeBytes}
	if gpus != nil {
		described.GPUCount = int64(len(gpus.GPUs))
	}
	return described
}

func declareGPUs(resources *domain.Resources, gpus *GPUProbe, flags Flags, capped, clamped *[]string, logf func(string, ...any)) {
	defer func() {
		if resources.GPUCount == 0 {
			resources.GPUModel, resources.GPUVRAMBytes = "", 0
		}
	}()
	asked := flags.GPUAuto || (flags.GPUCount != nil && *flags.GPUCount > 0)
	if !asked {
		return
	}
	if gpus == nil || !gpus.Probed {
		if flags.GPUAuto {
			logf("capacity: --gpu-count auto found no NVIDIA GPU (nvidia-smi unavailable); declaring none")
		}

		return
	}
	*capped = append(*capped, "gpu_count")
	if gpus.Unusable != "" && len(gpus.GPUs) > 0 {
		if flags.GPUAuto && gpus.UnusableCertain {
			logf("capacity: --gpu-count auto: the GPUs cannot be given to containers (%s); declaring none", gpus.Unusable)
			resources.GPUCount = 0
			return
		}

		logf("capacity: the GPUs may not reach containers (%s); keeping them", gpus.Unusable)
	}

	var count, vram int64
	model := ""
	for _, gpu := range gpus.GPUs {
		if flags.GPUAuto && slices.Contains(flags.MediaGPUs, int(count)) {
			logf("capacity: --gpu-count auto stops before GPU %d, which --media-gpus gives the media transcoder: declaring %d GPUs", count, count)
			break
		}
		if count == 0 {
			model, vram = gpu.Model, gpu.VRAMBytes
		} else if gpu.Model != model {
			logf("capacity: GPU %d (%s) differs from GPU 0 (%s); only the leading %d GPUs can be declared", gpu.Index, gpu.Model, model, count)
			break
		}
		vram = min(vram, gpu.VRAMBytes)
		count++
	}
	switch {
	case flags.GPUAuto:
		resources.GPUCount = count
	case *flags.GPUCount > count:
		logf("capacity: --gpu-count %d is above the %d usable GPUs; using %d", *flags.GPUCount, count, count)
		*clamped = append(*clamped, "gpu_count")
		resources.GPUCount = count
	}
	if resources.GPUCount == 0 {
		return
	}
	if flags.GPUModel == "" {
		resources.GPUModel = model
	}
	if flags.GPUVRAMBytes == nil {
		resources.GPUVRAMBytes = vram
	} else if *flags.GPUVRAMBytes > vram {

		logf("capacity: --gpu-vram-bytes %d is above the detected VRAM per GPU (%d); keeping the flag", *flags.GPUVRAMBytes, vram)
	}
}

func ceilShare(value int64) int64 {
	if value <= 0 {
		return 0
	}
	return int64(float64(value)*reserveShare + 0.999999)
}

func flagName(resource string) string {
	switch resource {
	case "cpu_millis":
		return "cpu-millis"
	case "memory_bytes":
		return "memory-bytes"
	case "scratch_bytes":
		return "scratch-bytes"
	}
	return resource
}

func ResolveEngine(configured string) string {
	if configured != "" {
		return configured
	}
	for _, name := range []string{"docker", "podman"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}
