package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/registryauth"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

const (
	SandboxOCI  = "oci"
	SandboxWASI = "wasi"

	SandboxNobodyID = 65532
)

const (
	SandboxBasePids = 64

	SandboxPidsPerGPU = 512

	DefaultSandboxMaxPids = 8192
)

func SandboxPidsLimit(gpus int, maxPids int64) int64 {
	if maxPids <= 0 {
		maxPids = DefaultSandboxMaxPids
	}
	limit := int64(SandboxBasePids) + int64(SandboxPidsPerGPU)*int64(max(gpus, 0))
	return max(min(limit, maxPids), SandboxBasePids)
}

func ParseSandboxMaxPids(name, value string, logf func(format string, args ...any)) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultSandboxMaxPids
	}
	maxPids, err := strconv.ParseInt(value, 10, 64)
	if err != nil || maxPids <= 0 {
		logf("%s=%q is not a positive integer; using %d", name, value, DefaultSandboxMaxPids)
		return DefaultSandboxMaxPids
	}
	if maxPids < SandboxBasePids {
		logf("%s=%d is under the base limit; using %d", name, maxPids, SandboxBasePids)
		return SandboxBasePids
	}
	return maxPids
}

type SandboxExecution struct {
	Sandbox contracts.ActionSandbox

	Entrypoint       string
	ActionRoot       string
	ActionEntrypoint string
	Workspace        string
	Timeout          time.Duration
	MemoryLimitMB    int64
	CPUMillis        int64
	OutputLimit      int64

	GPUDevices       []string
	GPULockDirectory string

	SHMBytes int64

	Interactive bool

	ResultOptional bool

	WorkloadID string
	AttemptID  string

	ScratchLimit int64

	Models map[string]string
}

func CodeRoot(resolved, entrypoint string) (string, string) {
	if info, err := os.Stat(resolved); entrypoint == "" && err == nil && info.IsDir() {
		return resolved, ""
	}
	if relative := filepath.Clean(entrypoint); entrypoint != "" && !filepath.IsAbs(relative) &&
		strings.HasSuffix(resolved, string(filepath.Separator)+relative) {
		return strings.TrimSuffix(resolved, string(filepath.Separator)+relative), filepath.ToSlash(relative)
	}
	return filepath.Dir(resolved), filepath.Base(resolved)
}

type SandboxResultError struct {
	message string
}

func (e *SandboxResultError) Error() string { return e.message }

const ExitTempFail = 75

type ActionFailedError struct {
	exitCode  int
	Retryable bool
	message   string
}

func (e *ActionFailedError) Error() string { return e.message }

type resultError struct {
	Retryable bool   `json:"retryable"`
	Code      string `json:"code"`
	Message   string `json:"message"`
}

func (e *resultError) UnmarshalJSON(data []byte) error {
	var message string
	if json.Unmarshal(data, &message) == nil {
		*e = resultError{Message: message}
		return nil
	}
	type plain resultError
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*e = resultError(value)
	return nil
}

func (e resultError) text() string {
	switch {
	case e.Code != "" && e.Message != "":
		return e.Code + ": " + e.Message
	case e.Code != "":
		return e.Code
	}
	return e.Message
}

func failedResult(path string, limit int64) *resultError {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > max(limit, defaultOutputLimit) {
		return nil
	}
	encoded, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var response struct {
		OK    bool         `json:"ok"`
		Error *resultError `json:"error"`
	}
	if json.Unmarshal(encoded, &response) != nil || response.OK || response.Error == nil {
		return nil
	}
	return response.Error
}

type SandboxResult struct {
	Result json.RawMessage
}

type SandboxRunner interface {
	Execute(context.Context, SandboxExecution) (SandboxResult, error)
}

type strongSandboxRunner struct {
	ociBinary      string
	wasmtimeBinary string

	maxPids int64

	registryAuth *registryauth.Store
}

func newStrongSandboxRunner(ociBinary, wasmtimeBinary string, maxPids int64, registryAuth *registryauth.Store) SandboxRunner {
	return &strongSandboxRunner{ociBinary: ociBinary, wasmtimeBinary: wasmtimeBinary, maxPids: maxPids, registryAuth: registryAuth}
}

func (r *strongSandboxRunner) Command(ctx context.Context, execution SandboxExecution) (*exec.Cmd, func() error, error) {
	switch execution.Sandbox.Runtime {
	case SandboxOCI:
		return r.ociCommand(ctx, execution)
	case SandboxWASI:
		command, err := r.wasiCommand(ctx, execution)
		return command, nil, err
	default:
		return nil, nil, fmt.Errorf("unsupported strong sandbox runtime %q", execution.Sandbox.Runtime)
	}
}

func (r *strongSandboxRunner) Execute(ctx context.Context, execution SandboxExecution) (SandboxResult, error) {
	command, removeGPUContainer, err := r.Command(ctx, execution)
	if err != nil {
		return SandboxResult{}, err
	}
	stdout := NewBoundedBuffer(execution.OutputLimit)
	stderr := NewBoundedBuffer(64 << 10)
	command.Stdout = stdout
	command.Stderr = stderr
	command.Stdin = nil
	err = command.Run()
	if removeGPUContainer != nil {

		if removeErr := removeGPUContainer(); removeErr != nil {
			log.Printf("GPU action container left running: %v", removeErr)
			return SandboxResult{}, removeErr
		}
	}
	path := filepath.Join(execution.Workspace, "result.json")
	if err != nil {
		if ctx.Err() != nil {
			return SandboxResult{}, fmt.Errorf("action sandbox terminated: %w", ctx.Err())
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {

			failure := &ActionFailedError{exitCode: exit.ExitCode(), Retryable: exit.ExitCode() == ExitTempFail,
				message: fmt.Sprintf("action sandbox failed: %v: %s", err, stderr.String())}
			if reported := failedResult(path, execution.OutputLimit); reported != nil {
				failure.Retryable = failure.Retryable || reported.Retryable
				if text := reported.text(); text != "" {
					failure.message = fmt.Sprintf("action sandbox failed: %v: %s: %s", err, text, stderr.String())
				}
			}
			return SandboxResult{}, failure
		}
		return SandboxResult{}, fmt.Errorf("action sandbox failed: %w: %s", err, stderr.String())
	}

	if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) && execution.ResultOptional {
		return SandboxResult{Result: json.RawMessage(`{}`)}, nil
	}
	return readSandboxResult(path, execution.OutputLimit)
}

func (r *strongSandboxRunner) ociRuntimeBinary() (string, error) {
	if r.ociBinary != "" {
		return r.ociBinary, nil
	}
	binary, err := exec.LookPath("docker")
	if err != nil {
		binary, err = exec.LookPath("podman")
	}
	if err != nil {
		return "", errors.New("Docker or Podman is required for OCI action sandboxes")
	}
	return binary, nil
}

var ErrImageNotPulled = errors.New("image unavailable")

const imagePullTimeout = 10 * time.Minute

func (r *strongSandboxRunner) EnsureImage(ctx context.Context, image string, pull bool) error {
	qualified, registry, digest, err := contracts.OCIImageReference(image)
	if err != nil {
		return err
	}
	binary, err := r.ociRuntimeBinary()
	if err != nil {
		return err
	}
	if imageHeld(ctx, binary, qualified, digest) {
		return nil
	}
	if !pull {
		return fmt.Errorf("%w: image %s is not on this Worker and the orchestrator's image policy does not allow pulling from %s; the operator must pull it (%s pull %s)",
			ErrImageNotPulled, image, registry, filepath.Base(binary), qualified)
	}
	pullContext, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()

	pullCommand, cleanup, err := r.registryAuth.PullCommand(pullContext, binary, qualified, registry)
	if err != nil {
		return err
	}
	output, err := pullCommand.CombinedOutput()
	cleanup()
	if err != nil {
		return r.registryAuth.PullError(qualified, registry, err, TruncateDetail(strings.TrimSpace(string(output))))
	}
	if !imageHeld(ctx, binary, qualified, digest) {
		return fmt.Errorf("pulled image %s does not match its digest %s", qualified, digest)
	}
	return nil
}

func imageHeld(ctx context.Context, binary, qualified, digest string) bool {
	inspectContext, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	output, err := exec.CommandContext(inspectContext, binary, "image", "inspect", "--format", "{{json .RepoDigests}}", qualified).Output()
	if err != nil {
		return false
	}
	var repoDigests []string
	if json.Unmarshal(bytes.TrimSpace(output), &repoDigests) != nil {
		return false
	}
	return slices.ContainsFunc(repoDigests, func(entry string) bool { return strings.HasSuffix(entry, "@"+digest) })
}

func (r *strongSandboxRunner) ociCommand(ctx context.Context, execution SandboxExecution) (*exec.Cmd, func() error, error) {
	image, _, _, err := contracts.OCIImageReference(execution.Sandbox.OCIImage)
	if err != nil {
		return nil, nil, err
	}
	binary, err := r.ociRuntimeBinary()
	if err != nil {
		return nil, nil, err
	}
	actionDirectory, entrypoint := execution.ActionRoot, execution.ActionEntrypoint
	if actionDirectory == "" {
		actionDirectory, entrypoint = filepath.Dir(execution.Entrypoint), filepath.Base(execution.Entrypoint)
	}

	workspace := execution.Workspace
	if actionDirectory, err = filepath.Abs(actionDirectory); err != nil {
		return nil, nil, err
	}
	if workspace, err = filepath.Abs(workspace); err != nil {
		return nil, nil, err
	}
	if strings.ContainsAny(actionDirectory+workspace, ",\n\r") {
		return nil, nil, errors.New("sandbox paths contain unsupported characters")
	}
	memoryBytes := execution.MemoryLimitMB << 20
	if memoryBytes <= 0 {
		memoryBytes = 128 << 20
	}
	cpus := float64(execution.CPUMillis) / 1000
	if cpus <= 0 {
		cpus = 1
	}
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {

		uid, gid = SandboxNobodyID, SandboxNobodyID
	}

	pidsLimit := SandboxPidsLimit(len(execution.GPUDevices), r.maxPids)
	args := []string{"run", "--rm", "--pull=never", "--network=none", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=" + strconv.FormatInt(pidsLimit, 10),
		"--memory=" + strconv.FormatInt(memoryBytes, 10), "--cpus=" + strconv.FormatFloat(cpus, 'f', 3, 64),
		"--user=" + strconv.Itoa(uid) + ":" + strconv.Itoa(gid), "--tmpfs=/tmp:rw,noexec,nosuid,nodev,size=67108864",
		"--mount=type=bind,src=" + actionDirectory + ",dst=/action,readonly",
		"--mount=type=bind,src=" + workspace + ",dst=/workspace",

		"--workdir=/workspace"}
	args = append(args, workloadLabels(execution.WorkloadID, execution.AttemptID)...)
	if execution.ScratchLimit > 0 {
		args = append(args, "--ulimit=fsize="+strconv.FormatInt(execution.ScratchLimit, 10), "--ulimit=core=0", "--log-driver=none")
	}
	if entrypoint != "" {

		args = append(args, "--env=BEAM_ACTION_ENTRYPOINT=/action/"+entrypoint)
	}
	args = append(args, "--env=BEAM_ACTION_REQUEST=/workspace/request.json",
		"--env=BEAM_ACTION_RESULT=/workspace/result.json",
		"--env=BEAM_HOST_RPC_DIR=/workspace/rpc")
	models, err := modelArgs(execution.Models)
	if err != nil {
		return nil, nil, err
	}
	args = append(args, models...)
	if execution.Interactive {
		args = append(args, "--interactive")
	}
	if len(execution.GPUDevices) == 0 {
		if execution.SHMBytes > 0 {
			args = append(args, "--shm-size="+strconv.FormatInt(execution.SHMBytes, 10))
		}
		args = append(args, image)
		args = append(args, execution.Sandbox.Command...)
		return exec.CommandContext(ctx, binary, args...), nil, nil
	}
	if err := CheckGPUContainerBinary(binary); err != nil {
		return nil, nil, err
	}

	owner := GPUOwner(execution.GPULockDirectory)
	if err := RemoveGPUContainers(binary, owner, execution.GPUDevices); err != nil {
		return nil, nil, err
	}
	nameBytes := make([]byte, 12)
	if _, err := rand.Read(nameBytes); err != nil {
		return nil, nil, err
	}
	name := "beam-action-" + hex.EncodeToString(nameBytes)
	devices := strings.Join(execution.GPUDevices, ",")
	shmBytes := memoryBytes
	if execution.SHMBytes > 0 {
		shmBytes = execution.SHMBytes
	}

	args = append(args, "--name="+name, "--label="+GPUOwnerLabel+"="+owner, "--label="+GPUContainerLabel+"="+devices,
		`--gpus="device=`+devices+`"`, GPUDriverCapabilitiesArg, "--shm-size="+strconv.FormatInt(shmBytes, 10),
		image)
	args = append(args, execution.Sandbox.Command...)
	command := exec.CommandContext(ctx, binary, args...)
	tieGPUContainerCLI(command)
	removeContainer := func() error {
		removeContext, cancel := context.WithTimeout(context.Background(), gpuContainerRemoveTimeout)
		defer cancel()
		return forceRemove(removeContext, binary, name)
	}
	command.Cancel = func() error {
		_ = removeContainer()
		return command.Process.Kill()
	}
	return command, removeContainer, nil
}

func withStderr(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if stderr := strings.TrimSpace(string(exit.Stderr)); stderr != "" {
			return fmt.Errorf("%w: %s", err, TruncateDetail(stderr))
		}
	}
	return err
}

func modelArgs(models map[string]string) ([]string, error) {
	if len(models) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(models))
	for name := range models {
		names = append(names, name)
	}
	sort.Strings(names)
	folders := make(map[string]string, len(models))
	args := make([]string, 0, len(models)+1)
	for _, name := range names {
		source, err := filepath.Abs(models[name])
		if err != nil {
			return nil, err
		}
		if !boundModelName.MatchString(name) || strings.ContainsAny(source, ",\n\r") {
			return nil, errors.New("a bound model's name or folder contains unsupported characters")
		}
		target := runcontrol.ModelsMountDir + "/" + name
		folders[name] = target
		args = append(args, "--mount=type=bind,src="+source+",dst="+target+",readonly")
	}
	encoded, err := json.Marshal(folders)
	if err != nil {
		return nil, err
	}
	return append(args, "--env="+runcontrol.ModelsEnv+"="+string(encoded)), nil
}

var boundModelName = regexp.MustCompile(`^[a-z][a-zA-Z0-9_]{0,63}$`)

func (r *strongSandboxRunner) wasiCommand(ctx context.Context, execution SandboxExecution) (*exec.Cmd, error) {
	if len(execution.Models) > 0 {

		return nil, errors.New("a WASI action gets no bound model on this Worker")
	}
	binary := r.wasmtimeBinary
	if binary == "" {
		var err error
		binary, err = exec.LookPath("wasmtime")
		if err != nil {
			return nil, errors.New("Wasmtime is required for WASI action sandboxes")
		}
	}
	if info, err := os.Stat(execution.Entrypoint); err == nil && info.IsDir() {

		return nil, errors.New("a WASI action's module is its entrypoint file, or its single-file artifact")
	}
	fuel := execution.Sandbox.Fuel
	if fuel == 0 {
		fuel = 100_000_000
	}
	memoryBytes := execution.MemoryLimitMB << 20
	if memoryBytes <= 0 {
		memoryBytes = 128 << 20
	}
	args := []string{"run",
		"-W", "fuel=" + strconv.FormatUint(fuel, 10),
		"-W", "max-memory-size=" + strconv.FormatInt(memoryBytes, 10),
		"-W", "max-instances=1", "-W", "max-memories=1", "-W", "max-tables=4",
		"--dir", execution.Workspace + "::/workspace",
		"--env", "BEAM_ACTION_REQUEST=/workspace/request.json",
		"--env", "BEAM_ACTION_RESULT=/workspace/result.json",
		"--env", "BEAM_HOST_RPC_DIR=/workspace/rpc",
		execution.Entrypoint}
	args = append(args, execution.Sandbox.Command...)
	return exec.CommandContext(ctx, binary, args...), nil
}

func readSandboxResult(path string, limit int64) (SandboxResult, error) {
	if limit <= 0 {
		limit = defaultOutputLimit
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return SandboxResult{}, &SandboxResultError{message: "action sandbox did not produce a regular result.json"}
	}
	file, err := os.Open(path)
	if err != nil {
		return SandboxResult{}, &SandboxResultError{message: "action sandbox did not produce result.json"}
	}
	defer file.Close()
	buffer := NewBoundedBuffer(limit)
	if _, err := io.Copy(buffer, file); err != nil {
		return SandboxResult{}, err
	}
	if buffer.Overflowed() {
		return SandboxResult{}, &SandboxResultError{message: "action sandbox result exceeded its limit"}
	}
	var response struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *resultError    `json:"error"`
	}
	if err := json.Unmarshal(buffer.Bytes(), &response); err != nil {
		return SandboxResult{}, &SandboxResultError{message: "action sandbox returned invalid result JSON"}
	}
	if !response.OK {
		failure := &ActionFailedError{message: "action sandbox: execution failed"}
		if response.Error != nil {
			failure.Retryable = response.Error.Retryable
			failure.message = "action sandbox: " + Fallback(response.Error.text(), "execution failed")
		}
		return SandboxResult{}, failure
	}
	if len(bytes.TrimSpace(response.Result)) == 0 || !json.Valid(response.Result) {
		return SandboxResult{}, &SandboxResultError{message: "action sandbox result payload is invalid"}
	}
	return SandboxResult{Result: response.Result}, nil
}

func ServeImagePolicy(registries []string, auth *registryauth.Store) func(ctx context.Context, engine, image string, progress modelserve.Progress) error {
	unavailable := func(format string, args ...any) error {
		return &modelserve.Error{Code: modelserve.CodeRuntimeUnavailable, Message: fmt.Sprintf(format, args...)}
	}
	return func(ctx context.Context, engine, image string, progress modelserve.Progress) error {
		qualified, registry, _, err := contracts.OCIImageReference(image)
		if err != nil {
			return unavailable("%s: %v", image, err)
		}
		held := func() bool {
			inspect, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			return exec.CommandContext(inspect, engine, "image", "inspect", "--format", "{{.Id}}", qualified).Run() == nil
		}
		if held() {
			return nil
		}
		allowed := slices.ContainsFunc(registries, func(entry string) bool {
			entry = strings.ToLower(strings.TrimSpace(entry))
			return entry == "*" || entry == registry || (entry == "index.docker.io" && registry == "docker.io")
		})
		if !allowed {
			return unavailable("image %s is not on this Worker and its orchestrator does not allow pulling from %s", image, registry)
		}
		if progress != nil {
			progress(map[string]any{"phase": "program", "message": "pulling " + qualified})
		}
		pull, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		pullCommand, cleanup, err := auth.PullCommand(pull, engine, qualified, registry)
		if err != nil {
			return unavailable("%s: %v", image, err)
		}
		output, err := pullCommand.CombinedOutput()
		cleanup()
		if err != nil {
			return &modelserve.Error{Code: modelserve.CodeRuntimeUnavailable, Retryable: true,
				Message: auth.PullError(qualified, registry, err, TruncateDetail(string(bytes.TrimSpace(output)))).Error()}
		}
		if !held() {
			return unavailable("pulled image %s does not resolve by its digest", qualified)
		}
		return nil
	}
}
