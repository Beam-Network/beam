package modelserve

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const EnvContainerGPU = "BEAM_SERVE_CONTAINER_GPU"

type containerGPUAccess struct {
	kind string
	args []string

	why string
}

var cdiSpecGlobs = []string{"/etc/cdi/nvidia*.yaml", "/etc/cdi/nvidia*.json", "/var/run/cdi/nvidia*.yaml", "/var/run/cdi/nvidia*.json"}

type ContainerGPU struct {
	Kind string

	Args []string

	Why string
}

func hostContainerGPU(gpu ContainerGPU) containerGPUAccess {
	why := strings.TrimSpace(gpu.Why)
	if why == "" {
		why = "set by the host"
	}
	switch strings.ToLower(strings.TrimSpace(gpu.Kind)) {
	case "none":
		return containerGPUAccess{kind: "none", why: why}
	case "nvidia":
		if len(gpu.Args) > 0 {
			return containerGPUAccess{kind: "nvidia", args: slices.Clone(gpu.Args), why: why}
		}
		return containerGPUAccess{kind: "none", why: "the host's nvidia GPU names no device arguments"}
	default:
		return containerGPUAccess{kind: "none", why: "the host's GPU kind " + strconv.Quote(gpu.Kind) + " is not none or nvidia"}
	}
}

func (m *Manager) containerGPU() containerGPUAccess {
	m.gpuOnce.Do(func() {
		if m.gpuHost != nil {
			m.gpu = hostContainerGPU(*m.gpuHost)
		} else {
			m.gpu = probeContainerGPU(m.engine, m.compute)
		}
		if m.gpu.kind != "none" || m.engine != "" {
			m.logf("model serving: containers get gpu %s (%s)", m.gpu.kind, m.gpu.why)
		}
	})
	return m.gpu
}

func probeContainerGPU(engine string, compute *ComputeProbe) containerGPUAccess {
	none := func(why string) containerGPUAccess { return containerGPUAccess{kind: "none", why: why} }
	if runtime.GOOS != "linux" {
		return none("containers run in a virtual machine on " + runtime.GOOS)
	}
	if engine == "" {
		return none("no container engine")
	}
	setting := strings.ToLower(strings.TrimSpace(os.Getenv(EnvContainerGPU)))
	switch setting {
	case "none":
		return none(EnvContainerGPU + "=none")
	case "", "auto", "nvidia":
	default:
		return none(EnvContainerGPU + " is not auto, none or nvidia")
	}
	if setting != "nvidia" {
		hasNvidia := false
		if compute != nil {
			for _, gpu := range compute.Snapshot().GPUs {
				hasNvidia = hasNvidia || gpu.Kind == "nvidia"
			}
		}
		if !hasNvidia {
			return none("no NVIDIA GPU (nvidia-smi)")
		}
	}
	cdi := false
	for _, pattern := range cdiSpecGlobs {
		if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
			cdi = true
			break
		}
	}
	if strings.Contains(filepath.Base(engine), "docker") {
		if dockerHasNvidiaRuntime(engine) {
			return containerGPUAccess{kind: "nvidia", args: []string{"--gpus=all"}, why: "docker with the nvidia runtime"}
		}
		if cdi {
			return containerGPUAccess{kind: "nvidia", args: []string{"--device=nvidia.com/gpu=all"}, why: "docker with the NVIDIA CDI devices"}
		}
	} else if cdi {
		return containerGPUAccess{kind: "nvidia", args: []string{"--device=nvidia.com/gpu=all"}, why: "the NVIDIA CDI devices"}
	}
	if setting == "nvidia" {
		return containerGPUAccess{kind: "nvidia", args: []string{"--gpus=all"}, why: EnvContainerGPU + "=nvidia"}
	}
	return none("the NVIDIA container toolkit is not set up for " + filepath.Base(engine))
}

func dockerHasNvidiaRuntime(engine string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, engine, "info", "--format", "{{json .Runtimes}}").Output()
	return err == nil && strings.Contains(string(output), `"nvidia"`)
}

type containerChoice struct {
	image string

	gpu string

	args []string
}

func chooseContainer(container ContainerRuntime, access containerGPUAccess, platform string) containerChoice {
	if access.kind != "none" {
		for _, variant := range container.Variants {
			if variant.GPU == access.kind && slices.Contains(variant.Platforms, platform) {
				return containerChoice{image: variant.Image, gpu: access.kind, args: access.args}
			}
		}
		if slices.Contains(container.GPU, access.kind) {
			return containerChoice{image: container.Image, gpu: access.kind, args: access.args}
		}
	}
	return containerChoice{image: container.Image, gpu: "none"}
}

func containerPlatform() string { return "linux/" + runtime.GOARCH }

type gpuState struct {
	gpuOnce sync.Once
	gpu     containerGPUAccess

	gpuHost *ContainerGPU
}
