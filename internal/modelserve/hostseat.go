package modelserve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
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

const HostSpecFile = "beam-host.json"

const HostSpecSchema = "beam-host/v1"

const HostSeatUnavailable = "host_runtime_unavailable"

type HostSpec struct {
	Schema string `json:"schema"`
	HostRuntime

	Models      map[string]HostModel `json:"models,omitempty"`
	Description string               `json:"description,omitempty"`
}

type HostModel struct {
	Config string `json:"config"`
	Source string `json:"source"`
	Format string `json:"format,omitempty"`
}

func ParseHostSpec(data []byte) (HostSpec, error) {
	var spec HostSpec
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return HostSpec{}, fmt.Errorf("%s: %v", HostSpecFile, err)
	}
	if spec.Schema != HostSpecSchema {
		return HostSpec{}, fmt.Errorf("%s: schema %q is not %s", HostSpecFile, spec.Schema, HostSpecSchema)
	}
	if len(spec.Platforms) == 0 || len(spec.Command) == 0 {
		return HostSpec{}, fmt.Errorf("%s: platforms and command are required", HostSpecFile)
	}
	for _, arg := range spec.Command {
		if arg == "" || strings.ContainsAny(arg, "\x00\n") {
			return HostSpec{}, fmt.Errorf("%s: invalid command argument", HostSpecFile)
		}
	}
	for name, model := range spec.Models {
		if name == "" || model.Config == "" || (model.Source != "huggingface" && model.Source != "beam-hub") {
			return HostSpec{}, fmt.Errorf("%s: model %q must name a config key and source huggingface or beam-hub", HostSpecFile, name)
		}
	}
	return spec, nil
}

type HostSeats struct {
	manager *Manager
	granted func() bool

	listFiles func(ctx context.Context, hub Hub, repo, revision string) ([]ModelFile, error)

	records string
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
}

func (m *Manager) HostSeats(granted func() bool) *HostSeats {
	seats := &HostSeats{manager: m, granted: granted, locks: map[string]*sync.Mutex{}}
	if m.state != "" {
		seats.records = filepath.Join(m.state, "host-seats")
		seats.sweepLeftovers()
	}
	seats.listFiles = seats.hubFiles
	return seats
}

func (h *HostSeats) Available() bool {
	return h != nil && h.manager != nil && h.manager.hostOK
}

func (h *HostSeats) Check(spec HostSpec) error {
	if h == nil || h.manager == nil {
		return failf(CodeRuntimeUnavailable, false, "this agent has no host runtime")
	}
	if !h.manager.hostOK {
		return failf(CodeRuntimeUnavailable, false, "the host runtime is not enabled on this agent (%s=enabled, macOS with sandbox-exec)", EnvHostRuntime)
	}
	if h.granted == nil || !h.granted() {
		return failf(CodeForbidden, false, "Studio has not granted this agent host.run")
	}
	if !slices.Contains(spec.Platforms, hostPlatform()) {
		return failf(CodeRuntimeUnavailable, false, "the program runs on %s, this machine is %s", strings.Join(spec.Platforms, ", "), hostPlatform())
	}
	return nil
}

func Retryable(err error) bool {
	var coded *Error
	if errors.As(err, &coded) {
		return coded.Retryable
	}
	return err != nil
}

type PreparedHost struct {
	Python   string
	EnvDir   string
	ToolDirs []string

	ToolRoots []string

	Models map[string]string
}

func (h *HostSeats) Prepare(ctx context.Context, spec HostSpec, config map[string]any, pinned map[string]PinnedModel, memoryBytes int64, logf func(string, ...any)) (PreparedHost, error) {
	if err := h.Check(spec); err != nil {
		return PreparedHost{}, err
	}
	progress := func(value map[string]any) {
		if logf != nil {
			logf("host runtime: %v", value)
		}
	}
	python, envDir, err := h.manager.envs.ensure(ctx, spec.HostRuntime, progress)
	if err != nil {
		return PreparedHost{}, err
	}
	tools, roots, err := hostExecutables(spec.Executables)
	if err != nil {
		return PreparedHost{}, err
	}
	prepared := PreparedHost{Python: python, EnvDir: envDir, ToolDirs: tools, ToolRoots: roots, Models: map[string]string{}}
	names := make([]string, 0, len(spec.Models))
	for name := range spec.Models {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		model := spec.Models[name]
		if bound, found := pinned[name]; found {
			folder, err := h.fetchPinned(ctx, model, bound, memoryBytes, progress)
			if err != nil {
				return PreparedHost{}, err
			}
			prepared.Models[name] = folder
			continue
		}
		hub, repo, revision, err := hubReference(config[model.Config], model.Source)
		if err != nil {
			return PreparedHost{}, failf(CodeInputInvalid, false, "setting %s: %v", model.Config, err)
		}
		folder, err := h.download(ctx, hub, repo, revision, memoryBytes, progress)
		if err != nil {
			return PreparedHost{}, err
		}
		prepared.Models[name] = folder
	}
	return prepared, nil
}

func hubReference(value any, declared string) (Hub, string, string, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return Hub{}, "", "", fmt.Errorf("must be {repo, revision}")
	}
	hub := Hub{Source: "huggingface"}
	if source, present := object["source"]; present {
		hub.Source, _ = source.(string)
	}
	switch hub.Source {
	case "huggingface":
		if declared == "beam-hub" {
			return Hub{}, "", "", fmt.Errorf("must be a Beam Hub model {source: \"beam-hub\", endpoint, repo, revision}")
		}
	case "beam-hub":
		hub.Endpoint, _ = object["endpoint"].(string)
		if !validHubOrigin(hub.Endpoint) {
			return Hub{}, "", "", fmt.Errorf("must name the Beam Hub's https origin as endpoint")
		}
	default:
		return Hub{}, "", "", fmt.Errorf("source must be huggingface or beam-hub")
	}
	repo, _ := object["repo"].(string)
	revision, _ := object["revision"].(string)
	if !repoPattern.MatchString(repo) || !revisionPattern.MatchString(revision) {
		return Hub{}, "", "", fmt.Errorf("must name a repo and a 40-hex revision")
	}
	return hub, repo, revision, nil
}

func (h *HostSeats) fetchPinned(ctx context.Context, declared HostModel, model PinnedModel, maxBytes int64, progress Progress) (string, error) {
	if declared.Source == "beam-hub" && model.Hub.Source != "beam-hub" {
		return "", failf(CodeInputInvalid, false, "%s must be a Beam Hub model", model.Repo)
	}
	if size := model.Bytes(); maxBytes > 0 && size > maxBytes {
		return "", failf(CodeCapacity, false, "%s is %d MiB, more than the seat's %d MiB of memory", model.Repo, size>>20, maxBytes>>20)
	}
	return h.manager.FetchPinned(ctx, model, progress)
}

const completeMarker = ".beam-complete"

func (h *HostSeats) download(ctx context.Context, hub Hub, repo, revision string, maxBytes int64, progress Progress) (string, error) {
	directory := h.manager.hf.ModelDirectory(hub, repo, revision)
	if folder, ok, err := completeModel(directory, repo, maxBytes); ok || err != nil {
		return folder, err
	}

	lock := h.lock(strings.ToLower(directory))
	lock.Lock()
	defer lock.Unlock()
	if folder, ok, err := completeModel(directory, repo, maxBytes); ok || err != nil {
		return folder, err
	}
	files, err := h.listFiles(ctx, hub, repo, revision)
	if err != nil {
		return "", err
	}
	total := int64(0)
	for _, file := range files {
		total += file.Size
	}
	if maxBytes > 0 && total > maxBytes {
		return "", failf(CodeCapacity, false, "%s is %d MiB, more than the seat's %d MiB of memory", repo, total>>20, maxBytes>>20)
	}
	folder, err := h.manager.hf.Download(ctx, hub, repo, revision, files, progress)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(folder, completeMarker), []byte(strconv.FormatInt(total, 10)+"\n"), 0o600); err != nil {
		return "", err
	}
	return folder, nil
}

func completeModel(directory, repo string, maxBytes int64) (string, bool, error) {
	marker, err := os.ReadFile(filepath.Join(directory, completeMarker))
	if err != nil {
		return "", false, nil
	}
	size, _ := strconv.ParseInt(strings.TrimSpace(string(marker)), 10, 64)
	if maxBytes > 0 && size > maxBytes {
		return "", false, failf(CodeCapacity, false, "%s is %d MiB, more than the seat's %d MiB of memory", repo, size>>20, maxBytes>>20)
	}
	return directory, true, nil
}

func (h *HostSeats) lock(key string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.locks == nil {
		h.locks = map[string]*sync.Mutex{}
	}
	lock := h.locks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		h.locks[key] = lock
	}
	return lock
}

func (h *HostSeats) hubFiles(ctx context.Context, hub Hub, repo, revision string) ([]ModelFile, error) {
	access, err := h.manager.hf.access(hub)
	if err != nil {
		return nil, err
	}
	address := fmt.Sprintf("%s/api/models/%s/revision/%s?blobs=true", access.endpoint, repo, url.PathEscape(revision))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, failf(CodeHFDownloadFailed, false, "invalid model URL")
	}
	request.Header.Set("User-Agent", "beam-agent")
	if access.token != "" {
		request.Header.Set("Authorization", "Bearer "+access.token)
	}
	listCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	response, err := access.client.Do(request.WithContext(listCtx))
	if err != nil {
		return nil, failf(CodeHFDownloadFailed, true, "list %s: %v", repo, redactURL(err))
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return nil, access.refused(repo, response.StatusCode)
	case response.StatusCode != http.StatusOK:
		return nil, failf(CodeHFDownloadFailed, response.StatusCode >= 500, "list %s: HTTP %d", repo, response.StatusCode)
	}
	var document struct {
		Gated    any `json:"gated"`
		Siblings []struct {
			Name string `json:"rfilename"`
			Size int64  `json:"size"`
			LFS  *struct {
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&document); err != nil {
		return nil, failf(CodeHFDownloadFailed, true, "list %s: %v", repo, err)
	}
	if gated, ok := document.Gated.(string); ok && gated != "" && gated != "false" {
		return nil, failf(CodeHFGated, false, "%s is gated: a Hugging Face token is needed", repo)
	}
	all := make([]ModelFile, 0, len(document.Siblings))
	for _, sibling := range document.Siblings {
		file := ModelFile{Path: sibling.Name, Size: sibling.Size}
		if sibling.LFS != nil {
			file.SHA256 = strings.ToLower(sibling.LFS.SHA256)
			if sibling.LFS.Size > 0 {
				file.Size = sibling.LFS.Size
			}
		}
		all = append(all, file)
	}
	selected := selectHubFiles(all)
	if access.source == "beam-hub" {
		for _, file := range selected {
			if !sha256Pattern.MatchString(file.SHA256) {
				return nil, failf(CodeHFDownloadFailed, false, "the Beam Hub lists %s of %s without its sha256", file.Path, repo)
			}
		}
	}
	weights := slices.ContainsFunc(selected, func(file ModelFile) bool {
		return strings.HasSuffix(file.Path, ".safetensors") || strings.HasSuffix(file.Path, ".bin")
	})
	if len(selected) == 0 || !weights {
		return nil, failf(CodeModelUnavailable, false, "%s@%s has no safetensors (or .bin) weights a host program can load", repo, revision)
	}
	return selected, nil
}

func selectHubFiles(all []ModelFile) []ModelFile {
	safetensors := slices.ContainsFunc(all, func(file ModelFile) bool { return strings.HasSuffix(file.Path, ".safetensors") })
	skipped := []string{".gguf", ".onnx", ".h5", ".msgpack", ".ot", ".tflite", ".mlmodel", ".pt", ".pth", ".ckpt"}
	var kept []ModelFile
	for _, file := range all {
		name := file.Path
		base := filepath.Base(name)
		switch {
		case !safeRelativePath(name), strings.HasPrefix(base, "."), strings.Contains(name, "/") && !strings.HasSuffix(name, ".json"):

			continue
		case slices.ContainsFunc(skipped, func(suffix string) bool { return strings.HasSuffix(name, suffix) }):
			continue
		case safetensors && strings.HasSuffix(name, ".bin"):
			continue
		}
		kept = append(kept, file)
	}
	return kept
}

type HostTask struct {
	Spec     HostSpec
	Prepared PreparedHost

	Program, Workspace string

	ReadOnly []string

	Reads []string

	Env map[string]string
}

type HostCommand struct {
	Cmd       *exec.Cmd
	profile   string
	seats     *HostSeats
	workspace string
	cache     metalCache
}

type HostLimits struct {
	MemoryBytes, ScratchBytes int64
}

type HostOutcome struct {
	MemoryExceeded, ScratchExceeded bool

	Peak, Written int64
}

func (h *HostSeats) Command(ctx context.Context, task HostTask) (*HostCommand, error) {
	if err := h.Check(task.Spec); err != nil {
		return nil, err
	}
	work := realPath(task.Workspace)
	program := realPath(task.Program)

	execs := toolRoots(task.Prepared.Python)
	if task.Prepared.EnvDir != "" {
		execs = appendUnique(execs, realPath(task.Prepared.EnvDir))
	}
	execs = appendUnique(execs, task.Prepared.ToolRoots...)
	modelNames := make([]string, 0, len(task.Prepared.Models))
	for name := range task.Prepared.Models {
		modelNames = append(modelNames, name)
	}
	slices.Sort(modelNames)
	models := map[string]string{}
	reads := []string{}
	for _, name := range modelNames {
		folder := realPath(task.Prepared.Models[name])
		models[name] = folder
		reads = append(reads, folder)
	}
	for _, dir := range task.Reads {
		reads = append(reads, realPath(dir))
	}

	executables := []string{task.Prepared.Python}
	for _, name := range task.Spec.Executables {
		if path, err := exec.LookPath(name); err == nil {
			executables = append(executables, path)
		}
	}

	scope := sha256.Sum256([]byte(work))
	cache, err := newMetalCache(metalCachePrefix(h.manager.stateKey), "seat"+hex.EncodeToString(scope[:5]), executables)
	if err != nil {
		return nil, err
	}
	built := false
	defer func() {
		if !built {
			cache.remove()
		}
	}()
	readOnly := make([]string, 0, len(task.ReadOnly))
	for _, dir := range task.ReadOnly {
		readOnly = append(readOnly, realPath(dir))
	}
	for _, dir := range []string{"tmp", "cache", "hf"} {
		if err := os.MkdirAll(filepath.Join(task.Workspace, dir), 0o700); err != nil {
			return nil, err
		}
	}
	profile := sandboxProfile{Work: work, Program: program, Reads: reads, Execs: execs, DenyReads: h.manager.deniedReads(),
		CacheDirs: cache.dirs, DenyWrites: readOnly}
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	profileFile, err := os.CreateTemp(filepath.Dir(work), ".beam-host-seat-*.sb")
	if err != nil {
		return nil, err
	}
	if _, err := profileFile.WriteString(profile.Render()); err != nil {
		profileFile.Close()
		os.Remove(profileFile.Name())
		return nil, err
	}
	profileFile.Close()
	encodedModels, _ := json.Marshal(models)
	pathDirs := append([]string{}, task.Prepared.ToolDirs...)
	if task.Prepared.EnvDir != "" {
		pathDirs = append(pathDirs, filepath.Join(task.Prepared.EnvDir, "bin"))
	}
	pathDirs = append(pathDirs, "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	device := "cpu"
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		device = "apple-metal"
	}
	env := map[string]string{
		"HOME": work, "TMPDIR": filepath.Join(work, "tmp"), "XDG_CACHE_HOME": filepath.Join(work, "cache"),
		"HF_HOME": filepath.Join(work, "hf"), "HF_HUB_OFFLINE": "1", "TRANSFORMERS_OFFLINE": "1",
		"LANG": "en_US.UTF-8", "PATH": strings.Join(pathDirs, ":"), "PYTHONUNBUFFERED": "1", "PYTHONDONTWRITEBYTECODE": "1",
		"BEAM_HOST_MODELS": string(encodedModels), "BEAM_HOST_DEVICE": device, "BEAM_HOST_RUNTIME": "host",
	}
	for key, value := range task.Env {
		env[key] = value
	}
	for key, value := range cache.env {
		env[key] = value
	}

	args := append([]string{"-n", "10", sandboxExec, "-f", profileFile.Name()}, hostCommand(task.Spec.Command, task.Prepared.Python, program)...)
	cmd := exec.CommandContext(ctx, "/usr/bin/nice", args...)
	cmd.Dir = work
	cmd.Env = envList(env)
	ownProcessGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			killProcessGroup(cmd.Process.Pid)
		}
		return nil
	}
	cmd.WaitDelay = 10 * time.Second
	built = true
	return &HostCommand{Cmd: cmd, profile: profileFile.Name(), seats: h, workspace: work, cache: cache}, nil
}

func (c *HostCommand) Run(ctx context.Context, limits HostLimits) (HostOutcome, error) {
	defer os.Remove(c.profile)
	defer c.cache.remove()

	stdout, stderr := c.Cmd.Stdout, c.Cmd.Stderr
	files := make([]*os.File, 0, 2)
	for _, name := range []string{".beam-stdout", ".beam-stderr"} {
		file, err := os.OpenFile(filepath.Join(c.workspace, name), os.O_RDWR|os.O_CREATE|os.O_TRUNC|openNoFollowModelserve, 0o600)
		if err != nil {
			for _, open := range files {
				open.Close()
			}
			return HostOutcome{}, err
		}
		files = append(files, file)
	}
	defer func() {
		for index, file := range files {
			writer := []io.Writer{stdout, stderr}[index]
			if writer != nil {
				if _, err := file.Seek(0, io.SeekStart); err == nil {
					_, _ = io.Copy(writer, io.LimitReader(file, 8<<20))
				}
			}
			file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	c.Cmd.Stdout, c.Cmd.Stderr = files[0], files[1]
	if err := c.Cmd.Start(); err != nil {
		return HostOutcome{}, err
	}
	pid := c.Cmd.Process.Pid
	watch := newProcessWatch(pid)
	record := c.seats.recordPath(pid)
	recorded := 0
	sample := func() int64 {
		rss, _ := watch.sample()
		if seen := watch.snapshot(); record != "" && len(seen) > recorded {
			recorded = len(seen)
			writeHostRecord(record, hostRecord{Root: pid, Workspace: c.workspace, Processes: seen})
		}
		return rss
	}
	sample()
	var outcome HostOutcome
	var mu sync.Mutex
	exited := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for tick := 1; ; tick++ {
			select {
			case <-ctx.Done():
				return
			case <-exited:
				return
			case <-ticker.C:
			}
			rss := sample()
			mu.Lock()
			outcome.Peak = max(outcome.Peak, rss)
			over := limits.MemoryBytes > 0 && rss > limits.MemoryBytes
			outcome.MemoryExceeded = outcome.MemoryExceeded || over
			mu.Unlock()
			if !over && limits.ScratchBytes > 0 && tick%5 == 0 {
				written := scratchBytes(c.workspace)
				mu.Lock()
				outcome.Written = written
				over = written > limits.ScratchBytes
				outcome.ScratchExceeded = over
				mu.Unlock()
			}
			if over {
				watch.killAll()
				return
			}
		}
	}()
	err := c.Cmd.Wait()
	watch.exited()
	close(exited)
	<-watched

	sample()
	watch.killAll()
	if record != "" {
		_ = os.Remove(record)
	}
	mu.Lock()
	defer mu.Unlock()
	return outcome, err
}

func (w *processWatch) snapshot() map[int]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.seen)
}

type hostRecord struct {
	Root      int            `json:"root"`
	Workspace string         `json:"workspace"`
	Processes map[int]string `json:"processes"`
}

func writeHostRecord(path string, record hostRecord) {
	encoded, err := json.Marshal(record)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	temporary := path + ".tmp"
	if os.WriteFile(temporary, encoded, 0o600) == nil {
		_ = os.Rename(temporary, path)
	}
}

func (h *HostSeats) recordPath(pid int) string {
	if h == nil || h.records == "" {
		return ""
	}
	return filepath.Join(h.records, strconv.Itoa(pid)+".json")
}

func (h *HostSeats) sweepLeftovers() {
	entries, err := os.ReadDir(h.records)
	if err != nil || len(entries) == 0 {
		return
	}
	output, err := psCommand().Output()
	if err != nil {
		return
	}
	running := parseProcesses(output)
	for _, entry := range entries {
		path := filepath.Join(h.records, entry.Name())
		data, err := os.ReadFile(path)
		var record hostRecord
		if strings.HasSuffix(entry.Name(), ".json") && err == nil && json.Unmarshal(data, &record) == nil {
			killed := 0
			for pid, started := range record.Processes {
				if process, alive := running[pid]; alive && pid > 1 && pid != os.Getpid() && process.started == started {
					killPID(pid)
					killed++
				}
			}
			if killed > 0 && h.manager != nil && h.manager.logf != nil {
				h.manager.logf("host seats: killed %d processes a previous agent left (%s)", killed, record.Workspace)
			}
		}
		_ = os.Remove(path)
	}
}

var scratchExcluded = map[string]bool{"inputs": true, "request.json": true, ".beam-stdout": true, ".beam-stderr": true}

func scratchBytes(workspace string) int64 {
	total := int64(0)
	_ = filepath.WalkDir(workspace, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if relative, relErr := filepath.Rel(workspace, path); relErr == nil && scratchExcluded[relative] {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func psCommand() *exec.Cmd {
	cmd := exec.Command("/bin/ps", "-A", "-o", "pid=,ppid=,pgid=,rss=,lstart=")
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	return cmd
}
