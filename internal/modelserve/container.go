package modelserve

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func ociEngine() string {
	if configured := strings.TrimSpace(os.Getenv("BEAM_SANDBOX_OCI_BINARY")); configured != "" {
		if path, err := exec.LookPath(configured); err == nil {
			return path
		}
		return ""
	}
	for _, name := range []string{"podman", "docker"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

type containerSpec struct {
	engine  string
	name    string
	runtime ContainerRuntime
	program string
	work    string

	persist   string
	model     mount
	base      *mount
	memoryMiB int64
	cpus      float64

	image string

	gpuArgs []string
	env     map[string]string

	labels map[string]string

	user string

	userns []string

	scratchLimit int64
}

type mount struct {
	source string
	target string
}

func containerArgs(spec containerSpec) []string {
	args := []string{"run", "--rm", "--interactive", "--pull=never",
		"--name=" + spec.name,
		"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--pids-limit=512",

		fmt.Sprintf("--memory=%dm", spec.memoryMiB), fmt.Sprintf("--memory-swap=%dm", spec.memoryMiB),
		"--cpus=" + strconv.FormatFloat(spec.cpus, 'f', 2, 64),
		"--user=" + containerUserArg(spec.user),
	}
	args = append(args, spec.userns...)
	if spec.scratchLimit > 0 {
		args = append(args, "--ulimit=fsize="+strconv.FormatInt(spec.scratchLimit, 10), "--ulimit=core=0", "--log-driver=none")
	}
	args = append(args,
		"--tmpfs=/tmp:rw,nosuid,nodev,size=256m",
		"--mount=type=bind,src="+spec.program+",dst=/action,readonly",
		"--mount=type=bind,src="+spec.work+",dst=/workspace",
	)
	if spec.persist != "" {
		args = append(args, "--mount=type=bind,src="+spec.persist+",dst="+containerPersistCache)
	}
	args = append(args,
		"--mount=type=bind,src="+spec.model.source+",dst="+spec.model.target+",readonly",
	)
	labels := spec.labels
	if len(labels) == 0 {
		labels = map[string]string{"beam.serve": "1"}
	}
	for _, key := range sortedKeys(labels) {
		args = append(args, "--label="+key+"="+labels[key])
	}
	if spec.base != nil {
		args = append(args, "--mount=type=bind,src="+spec.base.source+",dst="+spec.base.target+",readonly")
	}
	args = append(args, spec.gpuArgs...)
	args = append(args, "--workdir=/workspace")
	keys := sortedKeys(spec.env)
	for _, key := range keys {
		args = append(args, "--env="+key+"="+spec.env[key])
	}
	command := append([]string(nil), spec.runtime.Command...)
	if spec.runtime.Entrypoint != nil {
		if len(spec.runtime.Entrypoint) == 0 {
			args = append(args, "--entrypoint=")
		} else {
			args = append(args, "--entrypoint="+spec.runtime.Entrypoint[0])
			command = append(append([]string(nil), spec.runtime.Entrypoint[1:]...), command...)
		}
	}
	image := spec.image
	if image == "" {
		image = spec.runtime.Image
	}
	args = append(args, image)
	return append(args, command...)
}

func containerUserArg(user string) string {
	if user != "" {
		return user
	}
	return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
}

func ensureImage(ctx context.Context, engine, image string, progress Progress) error {
	inspect := exec.CommandContext(ctx, engine, "image", "inspect", "--format", "{{.Id}}", image)
	if err := inspect.Run(); err == nil {
		return nil
	}
	if progress != nil {
		progress(map[string]any{"phase": "program", "message": "pulling " + image})
	}
	pullCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	output, err := exec.CommandContext(pullCtx, engine, "pull", image).CombinedOutput()
	if err != nil {
		return failf(CodeRuntimeUnavailable, true, "pull %s: %v: %s", image, err, truncate(strings.TrimSpace(string(output)), 400))
	}
	return nil
}

func removeContainer(engine, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, engine, "rm", "--force", name).Run()
}
