package host

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/worker/gpulock"
)

const GPUDriverCapabilities = "compute,utility"

const GPUDriverCapabilitiesArg = "--env=NVIDIA_DRIVER_CAPABILITIES=" + GPUDriverCapabilities

const (
	GPUContainerLabel         = "beam.action.gpu.devices"
	GPUOwnerLabel             = "beam.action.gpu.owner"
	gpuContainerRemoveTimeout = 2 * time.Minute
)

const DefaultGPULockDirectory = gpulock.DefaultDirectory

func GPUOwner(lockDirectory string) string { return gpulock.Owner(lockDirectory) }

func forceRemove(ctx context.Context, binary string, ids ...string) error {
	output, err := exec.CommandContext(ctx, binary, append([]string{"rm", "-f"}, ids...)...).CombinedOutput()
	if err == nil {
		return nil
	}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if !strings.Contains(strings.ToLower(line), "no such container") {
			return fmt.Errorf("remove GPU action containers %s: %w: %s", strings.Join(ids, " "), err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

func CheckGPUContainerBinary(binary string) error {
	output, err := exec.Command(binary, "--version").Output()
	if err != nil {
		return fmt.Errorf("GPU actions: %s --version: %w", binary, withStderr(err))
	}
	if strings.Contains(strings.ToLower(filepath.Base(binary)+" "+string(output)), "podman") {
		return errors.New("GPU actions need Docker with the NVIDIA container toolkit; Podman is not supported")
	}
	return nil
}

func RemoveGPUContainers(binary, owner string, devices []string) error {
	if len(devices) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), gpuContainerRemoveTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, binary, "ps", "-a", "--filter", "label="+GPUOwnerLabel+"="+owner,
		"--filter", "label="+GPUContainerLabel, "--format", `{{.ID}} {{.Label "`+GPUContainerLabel+`"}}`).Output()
	if err != nil {
		return fmt.Errorf("list GPU action containers: %w", withStderr(err))
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		id, held, _ := strings.Cut(line, " ")
		if id != "" && slices.ContainsFunc(strings.Split(held, ","), func(device string) bool {
			return slices.Contains(devices, device)
		}) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return forceRemove(ctx, binary, ids...)
}

func removeLeftoverGPUContainers(ociBinary, lockDirectory string, declared int64) error {
	binary := ociBinary
	if binary == "" {
		var err error
		if binary, err = exec.LookPath("docker"); err != nil {
			return errors.New("GPU actions need Docker with the NVIDIA container toolkit")
		}
	}
	if err := CheckGPUContainerBinary(binary); err != nil {
		return err
	}
	if err := prepareGPULockDirectory(lockDirectory); err != nil {
		return fmt.Errorf("GPU lock directory %s (--gpu-lock-dir): %w", lockDirectory, err)
	}
	var locked []string
	for {
		devices, release, err := AcquireGPUs(lockDirectory, 1, declared)
		var busy *gpusBusyError
		if errors.As(err, &busy) {
			break
		}
		if err != nil {
			return err
		}
		defer release()
		locked = append(locked, devices...)
	}
	return RemoveGPUContainers(binary, GPUOwner(lockDirectory), locked)
}

type gpusBusyError = gpulock.BusyError
