package modelserve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type StoredModel struct {
	Path   string
	SHA256 string
	Size   int64

	Confidential bool

	RunID  string
	Output string
}

type StoreResolver func(dataset string, version int64) (StoredModel, error)

type Options struct {
	StateDirectory string

	ModelDirectory string
	Store          StoreResolver

	Data       AgentData
	HTTPClient *http.Client
	Logf       func(string, ...any)
	Now        func() time.Time
	Compute    *ComputeProbe

	AgentID string

	Engine string

	FetchProgram func(ctx context.Context, program Program) ([]byte, error)

	EnsureImage func(ctx context.Context, engine, image string, progress Progress) error

	ContainerUser *ContainerUser

	ContainerGPU *ContainerGPU

	ContainerScratchLimit int64

	KeepRecords bool

	Seat *ServeSeat

	FileClient *http.Client
}

type Manager struct {
	stateDir string
	state    string
	models   string
	store    StoreResolver
	data     AgentData
	logf     func(string, ...any)
	now      func() time.Time
	programs *programCache

	records *recordStore

	persist    *persistCache
	envs       *hostEnvironments
	hf         *HuggingFace
	compute    *ComputeProbe
	engine     string
	hostOK     bool
	bg         context.Context
	cancelBg   context.CancelFunc
	mu         sync.Mutex
	services   map[string]*service
	generation int
	closed     bool
	idleEvery  time.Duration

	slotWait time.Duration

	streamInterval time.Duration

	callHold time.Duration

	agentID  string
	stateKey string

	leases map[string]serviceLease

	gpuState

	ensureImage   func(ctx context.Context, engine, image string, progress Progress) error
	containerUser *ContainerUser

	scratchLimit int64

	seat *ServeSeat

	fileClient *http.Client
}

func New(options Options) *Manager {
	logf := options.Logf
	if logf == nil {
		logf = log.Printf
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	client := options.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}

	options.StateDirectory = absoluteDirectory(options.StateDirectory)
	models := options.ModelDirectory
	if models == "" {
		models = strings.TrimSpace(os.Getenv(EnvModelDir))
	}
	if models == "" {
		models = filepath.Join(options.StateDirectory, "models")
	}
	models = absoluteDirectory(models)
	serve := filepath.Join(options.StateDirectory, "serve")
	compute := options.Compute
	if compute == nil {
		compute = NewComputeProbe(models)
	}
	bg, cancel := context.WithCancel(context.Background())
	engine := strings.TrimSpace(options.Engine)
	if engine == "" {
		engine = ociEngine()
	}
	ensure := options.EnsureImage
	if ensure == nil {
		ensure = ensureImage
	}
	manager := &Manager{
		stateDir: options.StateDirectory, state: serve, models: models, store: options.Store, data: options.Data, logf: logf, now: now,
		programs: &programCache{directory: filepath.Join(serve, "programs"), client: client, fetch: options.FetchProgram},
		hf:       NewHuggingFace(models), compute: compute, engine: engine, hostOK: HostRuntimeEnabled(),
		ensureImage: ensure, containerUser: options.ContainerUser.effective(), scratchLimit: max(options.ContainerScratchLimit, 0),
		bg: bg, cancelBg: cancel, services: map[string]*service{}, leases: map[string]serviceLease{}, idleEvery: 15 * time.Second, slotWait: slotWait, streamInterval: StreamDeltaInterval, callHold: abandonedCallHold,
		agentID: strings.TrimSpace(options.AgentID), stateKey: stateKey(options.StateDirectory), fileClient: options.FileClient,
	}
	if options.KeepRecords && options.StateDirectory != "" && RecordsEnabled() {
		manager.records = &recordStore{dir: filepath.Join(options.StateDirectory, "serve-records"), logf: logf, now: now}
	}
	if quota := persistCacheQuota(); quota > 0 {
		manager.persist = &persistCache{root: filepath.Join(serve, "cache"), quota: quota, metalPrefix: metalCachePrefix(manager.stateKey)}
	}
	if options.Seat != nil {
		seat := *options.Seat
		manager.seat = &seat
	}
	if options.ContainerGPU != nil {
		gpu := *options.ContainerGPU
		gpu.Args = slices.Clone(gpu.Args)
		manager.gpuHost = &gpu
	}

	manager.removeStale()

	manager.removeLegacyCache()
	manager.envs = &hostEnvironments{directory: filepath.Join(serve, "envs"), sandbox: hostRuntimeSupported(), denyReads: manager.deniedReads()}
	go manager.idleLoop()
	return manager
}

func absoluteDirectory(directory string) string {
	if directory == "" || filepath.IsAbs(directory) {
		return directory
	}
	if absolute, err := filepath.Abs(directory); err == nil {
		return absolute
	}
	return directory
}

func stateKey(stateDir string) string {
	if absolute, err := filepath.Abs(stateDir); err == nil {
		stateDir = absolute
	}
	sum := sha256.Sum256([]byte(realPath(stateDir)))
	return hex.EncodeToString(sum[:6])
}

func (m *Manager) containerLabels() map[string]string {
	labels := map[string]string{"beam.serve": "1", "beam.serve.state": m.stateKey}
	if validLabelValue(m.agentID) {
		labels["beam.serve.agent"] = m.agentID
	}
	return labels
}

func validLabelValue(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, r := range value {
		if !(r == '_' || r == '-' || r == '.' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

func (m *Manager) deniedReads() []string {
	denies := []string{}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		denies = append(denies, realPath(home))
	}
	if m.stateDir != "" {
		denies = append(denies, realPath(m.stateDir))
	}
	return denies
}

func (m *Manager) Capabilities() (serve []string, host []string) {
	serve = []string{Capability, IdleNeverCapability}
	if m.engine != "" {
		serve = append(serve, ContainerCapability)
		if m.containerGPU().kind == "nvidia" {
			serve = append(serve, ContainerNvidiaCapability)
		}
	}
	if m.data != nil {
		serve = append(serve, JobCapability)
	}
	if m.records != nil {
		serve = append(serve, RecordsCapability)
	}
	if m.hostOK {
		host = []string{HostCapability}
	}
	return serve, host
}

func (m *Manager) ComputeMap() map[string]any { return m.compute.Map() }

func (m *Manager) HuggingFace() *HuggingFace { return m.hf }

func (m *Manager) Execute(ctx context.Context, operation string, payload json.RawMessage, auth Authorization, progress func(map[string]any) error) (map[string]any, error) {
	if !auth.Serve {
		return nil, failf(CodeForbidden, false, "this agent is not granted models.serve")
	}
	emit := func(value map[string]any) {
		if progress != nil {
			if err := progress(value); err != nil {
				m.logf("model service progress not delivered: %v", err)
			}
		}
	}
	result, err := m.execute(ctx, operation, payload, auth, emit)
	return result, contractError(err)
}

func (m *Manager) execute(ctx context.Context, operation string, payload json.RawMessage, auth Authorization, emit func(map[string]any)) (map[string]any, error) {
	switch operation {
	case OperationStart:
		request, err := ParseStartRequest(payload)
		if err != nil {
			return nil, err
		}
		return m.Start(ctx, request, auth, emit)
	case OperationCall:
		request, err := ParseCallRequest(payload)
		if err != nil {
			return nil, err
		}
		if request.Keep == nil {
			return m.Call(ctx, request, auth, emit)
		}
		if m.records == nil || auth.Scope != "" {
			return nil, failf(CodeKeepUnsupported, false, "this agent keeps no record of calls for this session")
		}
		started := m.now()
		result, err := m.Call(ctx, request, auth, emit)
		m.keepTurn(request, result, err, started)
		return result, err
	case OperationRecordRead:
		request, err := ParseRecordReadRequest(payload)
		if err != nil {
			return nil, err
		}
		if m.records == nil || auth.Scope != "" {
			return nil, failf(CodeKeepUnsupported, false, "this agent keeps no record of calls")
		}
		after := 0
		if request.After != nil {
			after = *request.After
		}
		page, err := m.records.read(request.RecordID, after)
		if err != nil {
			return nil, err
		}
		return resultMap(page)
	case OperationRecordDelete:
		request, err := ParseRecordDeleteRequest(payload)
		if err != nil {
			return nil, err
		}
		if m.records == nil || auth.Scope != "" {
			return nil, failf(CodeKeepUnsupported, false, "this agent keeps no record of calls")
		}
		deleted, err := m.records.remove(request.RecordID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"recordId": request.RecordID, "deleted": deleted}, nil
	case OperationJob:
		request, err := ParseJobRequest(payload)
		if err != nil {
			return nil, err
		}
		return m.Job(ctx, request, auth, emit)
	case OperationMediaAttach:
		request, err := ParseMediaAttachRequest(payload)
		if err != nil {
			return nil, err
		}
		return m.MediaAttach(ctx, request, auth, emit)
	case OperationMediaDetach:
		request, err := ParseMediaDetachRequest(payload)
		if err != nil {
			return nil, err
		}
		return m.MediaDetach(request, auth)
	case OperationCancel:
		ref, err := ParseCancelRequest(payload)
		if err != nil {
			return nil, err
		}
		if !m.inScope(auth.Scope, ref.ServiceID) {
			return nil, failf(CodeNotFound, false, "no running service %s on this agent", ref.ServiceID)
		}
		if ref.JobID != "" {
			return m.CancelJob(ref.ServiceID, ref.JobID)
		}
		return m.Cancel(ref.ServiceID, ref.RequestID)
	case OperationStop:
		ref, err := ParseStopRequest(payload)
		if err != nil {
			return nil, err
		}

		if !m.inScope(auth.Scope, ref.ServiceID) {

			return map[string]any{"serviceId": ref.ServiceID, "state": "stopped"}, nil
		}
		done := make(chan map[string]any, 1)
		go func() { done <- m.Stop(ref.ServiceID, "requested") }()
		select {
		case result := <-done:
			return result, nil
		case <-ctx.Done():
			return map[string]any{"serviceId": ref.ServiceID, "state": "stopping"}, nil
		}
	case OperationStatus:
		var ref StatusRequest
		if len(payload) > 0 && string(payload) != "null" {
			parsed, err := ParseStatusRequest(payload)
			if err != nil {
				return nil, err
			}
			ref = parsed
		}
		return m.status(auth.Scope, ref.ServiceID), nil
	}
	return nil, failf(CodeInputInvalid, false, "unknown operation %s", operation)
}

func contractError(err error) error {
	if err == nil {
		return nil
	}
	var coded *Error
	if errors.As(err, &coded) {
		return coded
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return failf(CodeProgramFailed, true, "interrupted: %v", err)
	}
	return failf(CodeProgramFailed, true, "%v", err)
}

type service struct {
	id         string
	generation int

	scope      string
	request    StartRequest
	state      string
	err        *Error
	stopReason string
	result     map[string]any
	session    *session
	dir        string
	work       string
	container  string
	socketDir  string

	metalCache metalCache

	persistKey string
	memoryMiB  int64
	modelBytes int64

	operations []string

	requests map[string]*activeRequest

	queue []*activeRequest

	job *runningJob

	media       *mediaAttachment
	lastUsed    time.Time
	stoppedAt   time.Time
	loadedAt    time.Time
	done        chan struct{}
	cancel      context.CancelFunc
	emitMu      sync.Mutex
	subscribers map[int]func(map[string]any)
	nextSub     int
}

func (svc *service) busy() bool { return len(svc.requests) > 0 }

func (svc *service) wake() {
	for _, waiting := range svc.queue {
		waiting.signal()
	}
}

func (svc *service) queued(id string) *activeRequest {
	for _, waiting := range svc.queue {
		if waiting.id == id {
			return waiting
		}
	}
	return nil
}

func (svc *service) dequeue(active *activeRequest) {
	svc.queue = slices.DeleteFunc(svc.queue, func(waiting *activeRequest) bool { return waiting == active })
}

type activeRequest struct {
	id     string
	cancel chan struct{}
	once   sync.Once

	wakeup chan struct{}
}

func (active *activeRequest) signal() {
	select {
	case active.wakeup <- struct{}{}:
	default:
	}
}

func (svc *service) emit(value map[string]any) {
	svc.emitMu.Lock()
	defer svc.emitMu.Unlock()
	for _, subscriber := range svc.subscribers {
		subscriber(value)
	}
}

func (svc *service) subscribe(fn func(map[string]any)) func() {
	svc.emitMu.Lock()
	if svc.subscribers == nil {
		svc.subscribers = map[int]func(map[string]any){}
	}
	id := svc.nextSub
	svc.nextSub++
	svc.subscribers[id] = fn
	svc.emitMu.Unlock()
	return func() {
		svc.emitMu.Lock()
		delete(svc.subscribers, id)
		svc.emitMu.Unlock()
	}
}

func (svc *service) sessionEnded() bool {
	if svc.session == nil {
		return false
	}
	select {
	case <-svc.session.done:
		return true
	default:
		return false
	}
}

func containerName(id string, generation int) string {
	sum := sha256.Sum256([]byte(id + "/" + strconv.Itoa(generation)))
	return "beam-serve-" + hex.EncodeToString(sum[:8])
}

func (m *Manager) Start(ctx context.Context, request StartRequest, auth Authorization, progress func(map[string]any)) (map[string]any, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if err := roomStartRefusal(request, auth); err != nil {
		return nil, err
	}
	if m.seat != nil {
		if err := m.seat.validate(); err != nil {
			return nil, failf(CodeRuntimeUnavailable, false, "%v", err)
		}
		if err := m.seat.servedBy(request.Program.Predict); err != nil {
			return nil, err
		}
	}
	switch request.Runtime {
	case "host":
		if !auth.Host {
			return nil, failf(CodeForbidden, false, "this agent is not granted host.run")
		}
		if !m.hostOK {
			return nil, failf(CodeRuntimeUnavailable, false, "the host runtime is not enabled on this machine (%s=enabled, macOS only)", EnvHostRuntime)
		}
		if !contains(request.Program.Predict.Runtimes.Host.Platforms, hostPlatform()) {
			return nil, failf(CodeRuntimeUnavailable, false, "the program's host runtime does not support %s", hostPlatform())
		}
	case "container":
		if m.engine == "" {
			return nil, failf(CodeRuntimeUnavailable, false, "no container engine (podman or docker) on this machine")
		}
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, failf(CodeRuntimeUnavailable, true, "the agent is stopping")
	}
	svc := m.services[request.ServiceID]
	if svc != nil && svc.scope != auth.Scope {

		m.mu.Unlock()
		return nil, failf(CodeInputInvalid, false, "serviceId %s is already in use on this agent", request.ServiceID)
	}
	if auth.Room() && !m.leasedLocked(auth.Scope, request.ServiceID, m.now()) {
		m.mu.Unlock()
		return nil, failf(CodeLeaseExpired, false, "the room session %s has no live lease", request.ServiceID)
	}
	if svc != nil && svc.state == "ready" && svc.sessionEnded() {

		svc.state, svc.stopReason, svc.stoppedAt = "failed", "failed", m.now()
		svc = nil
	}
	if m.seat != nil {

		for id, other := range m.services {
			if id != request.ServiceID && (other.state == "starting" || other.state == "ready" || other.state == "stopping") {
				m.mu.Unlock()
				return nil, failf(CodeBusy, true, "this seat serves the service %s", id)
			}
		}
	}
	if svc != nil && (svc.state == "starting" || svc.state == "ready" || svc.state == "stopping") {
		if !sameSpec(svc.request, request) {
			m.mu.Unlock()
			return nil, failf(CodeInputInvalid, false, "serviceId %s already serves another model", request.ServiceID)
		}
	} else {
		memory := requiredMemoryMiB(request, 0)
		if err := m.roomCapRefusalLocked(auth, memory); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		if total := int64(totalMemory() >> 20); total > 0 {
			used := int64(0)
			for _, other := range m.services {
				if other.state == "starting" || other.state == "ready" {
					used += other.memoryMiB
				}
			}
			if used+memory > total*85/100 {
				m.mu.Unlock()
				return nil, failf(CodeCapacity, true, "%d MiB needed, %d MiB of %d MiB already held by other models", memory, used, total)
			}
		}
		m.generation++
		runCtx, cancel := context.WithCancel(m.bg)
		svc = &service{id: request.ServiceID, generation: m.generation, scope: auth.Scope, request: request, state: "starting", memoryMiB: memory,
			dir:  filepath.Join(m.state, "services", request.ServiceID+"-"+strconv.Itoa(m.generation)),
			done: make(chan struct{}), cancel: cancel}
		m.services[request.ServiceID] = svc
		go m.run(runCtx, svc)
	}
	m.mu.Unlock()
	unsubscribe := svc.subscribe(progress)
	defer unsubscribe()
	select {
	case <-svc.done:
	case <-ctx.Done():

		if errors.Is(ctx.Err(), context.DeadlineExceeded) {

			go m.stop(svc.id, "expired", func(current *service) bool { return current == svc && current.state == "starting" })
		}
		return nil, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if svc.state == "ready" && !svc.sessionEnded() {
		return cloneMap(svc.result), nil
	}
	if svc.err != nil {
		return nil, svc.err
	}
	return nil, failf(CodeNotFound, false, "the service %s is %s", svc.id, svc.state)
}

func requiredMemoryMiB(request StartRequest, modelBytes int64) int64 {
	if request.Resources.MemoryMiB > 0 {
		return request.Resources.MemoryMiB
	}
	resources := Resources{}
	if request.Program.Predict.Resources != nil {
		resources = *request.Program.Predict.Resources
	}
	if modelBytes == 0 {
		for _, file := range request.Model.Files {
			modelBytes += file.Size
		}
		if request.Model.Base != nil {
			for _, file := range request.Model.Base.Files {
				modelBytes += file.Size
			}
		}
	}
	factor := resources.ModelMemoryFactor
	if factor <= 0 {
		factor = 1.2
	}
	base := int64(512)
	if resources.MemoryMiB != nil {
		base = *resources.MemoryMiB
	}
	memory := base + int64(math.Ceil(float64(modelBytes)*factor/(1<<20)))
	return max(memory, 512)
}

func (m *Manager) run(ctx context.Context, svc *service) {
	defer svc.cancel()
	operations, err := m.load(ctx, svc)
	m.mu.Lock()
	session := svc.session
	if err != nil || svc.state != "starting" {

		state, reason, failure := svc.state, svc.stopReason, svc.err
		if svc.state == "starting" {
			state, reason, failure = "failed", "failed", codeOf(err, CodeProgramFailed)
			if ctx.Err() != nil {
				state, reason, failure = "stopped", "requested", failf(CodeNotFound, false, "the service was stopped while starting")
			}
		}
		stopping := svc.state == "stopping"
		m.mu.Unlock()
		if session != nil {
			session.kill()
		}
		m.cleanup(svc)
		if !stopping {

			m.mu.Lock()
			svc.state, svc.stopReason, svc.err, svc.stoppedAt = state, reason, failure, m.now()
			m.mu.Unlock()
		}
		close(svc.done)
		if err != nil && ctx.Err() == nil {
			m.logf("model service %s failed to start: %v", svc.id, err)
		}
		return
	}
	svc.state = "ready"
	svc.operations = operations
	svc.loadedAt = m.now()
	svc.lastUsed = svc.loadedAt
	isolation := "container"
	if svc.request.Runtime == "host" {
		isolation = "host-sandbox"
	}
	svc.result = map[string]any{
		"serviceId": svc.id, "state": "ready", "runtime": svc.request.Runtime,
		"operations": operations,
		"model":      map[string]any{"bytes": svc.modelBytes},
		"loadedAt":   svc.loadedAt.UTC().Format(time.RFC3339), "idleSeconds": svc.request.IdleSeconds,
		"isolation": isolation,
		"memoryMiB": svc.memoryMiB,
	}
	m.mu.Unlock()
	close(svc.done)
	m.logf("model service %s ready: %s@%s (%s, %s)", svc.id, svc.request.Program.Package, svc.request.Program.Version, svc.request.Runtime, strings.Join(operations, ", "))
	select {
	case <-session.done:
		m.mu.Lock()
		unexpected := svc.state == "ready"
		m.mu.Unlock()
		if unexpected {
			m.cleanup(svc)
			m.mu.Lock()
			if svc.state == "ready" {
				svc.state, svc.stopReason, svc.stoppedAt = "failed", "failed", m.now()
				svc.err = session.failureNow()
				m.logf("model service %s stopped unexpectedly: %v", svc.id, svc.err)
			}
			m.mu.Unlock()
		}
	case <-ctx.Done():
	}
}

func (m *Manager) load(ctx context.Context, svc *service) ([]string, error) {
	request := svc.request
	svc.emit(map[string]any{"phase": "program", "message": request.Program.Package + "@" + request.Program.Version})
	program, err := m.programs.ensure(ctx, request.Program)
	if err != nil {
		return nil, err
	}

	declared, err := archiveManifest(program)
	if err != nil {
		return nil, failf(CodeProgramFailed, false, "%s@%s: %v", request.Program.Package, request.Program.Version, err)
	}
	if !sameManifest(declared, request.Program.Predict) {
		return nil, failf(CodeProgramFailed, false, "%s@%s: the %s manifest sent differs from the program's catalog.predict", request.Program.Package, request.Program.Version, SchemaID)
	}
	model, base, bytes, err := m.resolveModels(ctx, request, svc.emit)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	svc.modelBytes = bytes
	m.mu.Unlock()
	_ = os.RemoveAll(svc.dir)
	work := filepath.Join(svc.dir, "work")
	options := request.Options
	if m.seat != nil {

		work = m.seat.Workspace
		clearServiceFolders(work)
		options = m.seat.splitOptions(options)
		m.logf("model service %s loads with options.split %s", svc.id, options["split"])
	}
	m.mu.Lock()
	svc.work = work
	m.mu.Unlock()
	for _, dir := range []string{rpcDir, outDir, "tmp", "cache", "hf", "model", "model-base"} {
		if err := os.MkdirAll(filepath.Join(work, dir), 0o700); err != nil {
			return nil, err
		}
	}
	persist, err := m.persistFolder(svc, program, model, base)
	if err != nil {
		return nil, failf(CodeRuntimeUnavailable, true, "prepare the program's cache folder: %v", err)
	}
	if persist != "" && request.Runtime == "container" {

		if err := os.MkdirAll(filepath.Join(work, filepath.Base(containerPersistCache)), 0o700); err != nil {
			return nil, err
		}
	}
	if request.Runtime == "container" {

		owned, shared := containerFolders(work, program, persist, model, base)
		if err := m.containerUser.handOver(owned...); err != nil {
			return nil, failf(CodeRuntimeUnavailable, true, "hand the service's files to its container user: %v", err)
		}
		if err := m.containerUser.shareReadOnly(shared...); err != nil {
			return nil, failf(CodeRuntimeUnavailable, true, "let the service's container user read its models: %v", err)
		}
	}
	threads := max(1, min(runtime.NumCPU()-1, 8))
	if cpu := request.Resources.CPUMillis; cpu != nil {
		threads = max(1, int((*cpu+999)/1000))
	}
	env := map[string]string{
		"BEAM_PREDICT_PROTOCOL": ProgramProtocol, "BEAM_PREDICT_RUNTIME": request.Runtime,
		"BEAM_PREDICT_THREADS": strconv.Itoa(threads), "OMP_NUM_THREADS": strconv.Itoa(threads),
		"HF_HUB_OFFLINE": "1", "PYTHONUNBUFFERED": "1", "PYTHONDONTWRITEBYTECODE": "1",
	}
	if persist != "" {
		env[persistCacheEnv] = persist
		if request.Runtime == "container" {
			env[persistCacheEnv] = containerPersistCache
		}
	}
	var cmd *exec.Cmd
	frameModel := LoadModel{Format: request.Model.Format, Entry: request.Model.EntryPath(), Files: request.Model.Files}
	switch request.Runtime {
	case "container":
		container := *request.Program.Predict.Runtimes.Container
		choice := chooseContainer(container, m.containerGPU(), containerPlatform())
		if err := m.ensureImage(ctx, m.engine, choice.image, svc.emit); err != nil {
			return nil, err
		}
		name := containerName(svc.id, svc.generation)
		m.mu.Lock()
		svc.container = name
		m.mu.Unlock()
		removeContainer(m.engine, name)
		modelMount, modelPath := containerModelPath(model, "/workspace/model")
		frameModel.Path = modelPath
		spec := containerSpec{engine: m.engine, name: name, runtime: container, program: program, work: work, persist: persist,
			model: modelMount, memoryMiB: svc.memoryMiB, cpus: float64(threads), env: env, labels: m.containerLabels(),
			image: choice.image, gpuArgs: choice.args, user: m.containerUser.arg(), userns: m.containerUser.usernsArgs(),
			scratchLimit: m.scratchLimit}
		if base != nil {
			baseMount, basePath := containerModelPath(*base, "/workspace/model-base")
			spec.base = &baseMount
			frameModel.Base = baseLoadModel(*request.Model.Base, basePath)
		}
		device := "cpu"
		if choice.gpu != "none" {
			device = choice.gpu
		}
		for key, value := range map[string]string{"BEAM_PREDICT_DEVICE": device, "BEAM_PREDICT_LOOPBACK_PORT": "8080",
			"BEAM_PREDICT_SOCKET": "/tmp/beam-inner.sock",
			"HOME":                "/workspace", "TMPDIR": "/tmp", "XDG_CACHE_HOME": "/workspace/cache", "HF_HOME": "/workspace/hf", "LANG": "C.UTF-8",
			"BEAM_PREDICT_PROGRAM_DIR": "/action", "BEAM_PREDICT_OUT_DIR": "/workspace/" + outDir} {
			spec.env[key] = value
		}
		cmd = exec.Command(m.engine, containerArgs(spec)...)
		cmd.Env = os.Environ()
	case "host":
		host := *request.Program.Predict.Runtimes.Host
		python, envDir, err := m.envs.ensure(ctx, host, svc.emit)
		if err != nil {
			return nil, err
		}
		toolDirs, toolFolders, err := hostExecutables(host.Executables)
		if err != nil {
			return nil, err
		}

		socketDir := m.socketDir(svc)
		if err := os.MkdirAll(socketDir, 0o700); err != nil {
			return nil, err
		}
		m.mu.Lock()
		svc.socketDir = socketDir
		m.mu.Unlock()
		frameModel.Path = model.path
		reads := []string{model.readPath()}
		if base != nil {
			frameModel.Base = baseLoadModel(*request.Model.Base, base.path)
			reads = append(reads, base.readPath())
		}
		execs := toolRoots(python)
		if envDir != "" {
			execs = appendUnique(execs, realPath(envDir))
		}
		execs = appendUnique(execs, toolFolders...)
		executables := []string{python}
		for _, name := range host.Executables {
			if path, err := exec.LookPath(name); err == nil {
				executables = append(executables, path)
			}
		}

		m.mu.Lock()
		persistKey := svc.persistKey
		m.mu.Unlock()
		var cache metalCache
		if persistKey != "" {
			cache, err = m.persist.metalCache(persistKey, executables)
		} else {
			cache, err = newMetalCache(metalCachePrefix(m.stateKey), filepath.Base(socketDir), executables)
		}
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		svc.metalCache = cache
		m.mu.Unlock()
		for key, value := range cache.env {
			env[key] = value
		}
		profile := sandboxProfile{Work: realPath(work), Program: realPath(program), Reads: reads, Execs: execs,
			DenyReads: m.deniedReads(), CacheDirs: cache.dirs, SocketDir: realPath(socketDir)}
		if persist != "" {

			profile.WriteDirs = append(profile.WriteDirs, realPath(persist))
			profile.NoLinkDirs = append(profile.NoLinkDirs, realPath(persist))
		}
		if m.seat != nil {
			profile.SeatSocketDir = filepath.Dir(filepath.Join(realPath(work), filepath.FromSlash(SeatSocketPath)))
		}
		if err := profile.Validate(); err != nil {
			return nil, err
		}
		profilePath := filepath.Join(svc.dir, "sandbox.sb")
		if err := os.WriteFile(profilePath, []byte(profile.Render()), 0o600); err != nil {
			return nil, err
		}
		device := "cpu"
		if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
			device = "apple-metal"
		}
		pathDirs := append([]string{}, toolDirs...)
		if envDir != "" {
			pathDirs = append(pathDirs, filepath.Join(envDir, "bin"))
		}
		pathDirs = append(pathDirs, "/usr/bin", "/bin", "/usr/sbin", "/sbin")
		for key, value := range map[string]string{"BEAM_PREDICT_DEVICE": device, "BEAM_PREDICT_SOCKET": filepath.Join(socketDir, "inner.sock"),
			"HOME": work, "TMPDIR": filepath.Join(work, "tmp"), "XDG_CACHE_HOME": filepath.Join(work, "cache"),
			"HF_HOME": filepath.Join(work, "hf"), "LANG": "en_US.UTF-8", "PATH": strings.Join(pathDirs, ":"),
			"BEAM_PREDICT_PROGRAM_DIR": program, "BEAM_PREDICT_OUT_DIR": filepath.Join(work, outDir)} {
			env[key] = value
		}
		args := append([]string{"-f", profilePath}, hostCommand(host.Command, python, program)...)
		cmd = exec.Command(sandboxExec, args...)
		cmd.Dir = work
		cmd.Env = envList(env)
	}
	ownProcessGroup(cmd)
	svc.emit(map[string]any{"phase": "loading", "message": "loading the model"})
	session, err := startSession(cmd, svc.id, m.logf)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	svc.session = session
	m.mu.Unlock()
	if request.Runtime == "host" && cmd.Process != nil {

		watch := newProcessWatch(cmd.Process.Pid)
		session.setWatch(watch)
		limit := svc.memoryMiB * 5 / 4
		go watch.run(ctx, session.done, limit<<20, 2*time.Second, func(rss int64) {
			session.fail(failf(CodeProgramFailed, false, "out_of_memory: the program used %d MiB, over %d MiB", rss>>20, limit))
		})
	}
	loadSeconds := 0
	if request.Program.Predict.Resources != nil {
		loadSeconds = request.Program.Predict.Resources.LoadSeconds
	}
	timeout := time.Duration(loadSeconds) * 3 * time.Second
	timeout = min(max(timeout, 2*time.Minute), 30*time.Minute)
	var concurrency *int
	if declared := request.Program.Predict.Concurrency; declared != nil {
		concurrency = &declared.Max
	}
	operations, err := session.load(ctx, frameModel, options, concurrency, timeout)
	if err != nil {
		return nil, err
	}
	for _, name := range operations {
		if _, declared := request.Program.Predict.Operation(name); !declared {
			return nil, failf(CodeProgramFailed, false, "the program serves operation %q, which its manifest does not declare", name)
		}
	}
	return operations, nil
}

func (m *Manager) persistFolder(svc *service, program string, model resolvedModel, base *resolvedModel) (string, error) {
	if m.persist == nil {
		return "", nil
	}
	request := svc.request
	models := []string{modelIdentity(request.Model, model)}
	owner := persistOwner{Program: program, Models: []string{model.readPath()}}
	if base != nil && request.Model.Base != nil {
		models = append(models, "base\x00"+modelIdentity(*request.Model.Base, *base))
		owner.Models = append(owner.Models, base.readPath())
	}
	key := persistKey(svc.scope, request.Runtime, request.Program.ArtifactSHA256, models...)
	files, err := m.persist.prepare(key, owner)
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	svc.persistKey = key
	m.mu.Unlock()
	return files, nil
}

func archiveManifest(program string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(program, "beam-action.json"))
	if err != nil {
		return Manifest{}, errors.New("the archive has no beam-action.json")
	}
	var action struct {
		Catalog struct {
			Predict *Manifest `json:"predict"`
		} `json:"catalog"`
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		return Manifest{}, err
	}
	if action.Catalog.Predict == nil {
		return Manifest{}, errors.New("the program declares no catalog.predict")
	}
	return *action.Catalog.Predict, nil
}

func sameManifest(a, b Manifest) bool {
	left, errLeft := decodeAny(a.Raw())
	right, errRight := decodeAny(b.Raw())
	return errLeft == nil && errRight == nil && sameJSON(left, right)
}

func sameJSON(a, b any) bool {
	switch left := a.(type) {
	case json.Number:
		right, ok := b.(json.Number)
		if !ok {
			return false
		}
		x, okX := new(big.Rat).SetString(left.String())
		y, okY := new(big.Rat).SetString(right.String())
		return okX && okY && x.Cmp(y) == 0
	case map[string]any:
		right, ok := b.(map[string]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for key, value := range left {
			other, found := right[key]
			if !found || !sameJSON(value, other) {
				return false
			}
		}
		return true
	case []any:
		right, ok := b.([]any)
		if !ok || len(left) != len(right) {
			return false
		}
		for index := range left {
			if !sameJSON(left[index], right[index]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func sameSpec(a, b StartRequest) bool {
	spec := func(request StartRequest) string {
		data, _ := json.Marshal([]any{request.Program.Package, request.Program.Version, request.Program.ArtifactSHA256, request.Runtime, request.Model})
		return string(data)
	}
	return spec(a) == spec(b)
}

type resolvedModel struct {
	path string
	dir  string

	sha256 string
}

func (model resolvedModel) readPath() string {
	if model.dir != "" {
		return realPath(model.dir)
	}
	return realPath(model.path)
}

func (m *Manager) resolveModels(ctx context.Context, request StartRequest, emit func(map[string]any)) (resolvedModel, *resolvedModel, int64, error) {
	model, bytes, err := m.resolveModel(ctx, request.Model, request.HubKey, emit)
	if err != nil {
		return resolvedModel{}, nil, 0, err
	}
	if request.Model.Base == nil {
		return model, nil, bytes, nil
	}
	base, baseBytes, err := m.resolveModel(ctx, *request.Model.Base, request.HubKey, emit)
	if err != nil {
		return resolvedModel{}, nil, 0, err
	}
	return model, &base, bytes + baseBytes, nil
}

func (m *Manager) resolveModel(ctx context.Context, source ModelSource, hubKey string, emit func(map[string]any)) (resolvedModel, int64, error) {
	switch source.Source {
	case "huggingface", "beam-hub":
		hub := HubOf(source)
		if source.Source == "beam-hub" {
			hub.Token = hubKey
		}
		dir, err := m.hf.Download(ctx, hub, source.Repo, source.Revision, source.Files, emit)
		if err != nil {
			return resolvedModel{}, 0, err
		}
		size := int64(0)
		for _, file := range source.Files {
			size += file.Size
		}
		return resolvedModel{path: dir, dir: dir}, size, nil
	case "agent-store":
		if m.store == nil {
			return resolvedModel{}, 0, failf(CodeModelUnavailable, false, "this agent has no durable store")
		}
		stored, err := m.store(source.Dataset, source.Version)
		if err != nil {
			return resolvedModel{}, 0, failf(CodeModelUnavailable, false, "%s v%d is not in this agent's store", source.Dataset, source.Version)
		}
		if strings.TrimSpace(stored.RunID) == "" || strings.TrimSpace(stored.Output) == "" {
			return resolvedModel{}, 0, failf(CodeModelUnavailable, false, "%s v%d is not a run output: only models kept from a run are served", source.Dataset, source.Version)
		}
		if source.SHA256 != nil && !strings.EqualFold(strings.TrimPrefix(stored.SHA256, "sha256:"), *source.SHA256) {
			return resolvedModel{}, 0, failf(CodeModelUnavailable, false, "%s v%d does not match its sha256", source.Dataset, source.Version)
		}
		return resolvedModel{path: stored.Path, sha256: stored.SHA256}, stored.Size, nil
	}
	return resolvedModel{}, 0, failf(CodeInputInvalid, false, "unknown model source")
}

func containerFolders(work, program, persist string, model resolvedModel, base *resolvedModel) (owned, shared []string) {
	owned = []string{work, program}
	if persist != "" {
		owned = append(owned, persist)
	}
	shared = []string{model.readPath()}
	if base != nil {
		shared = append(shared, base.readPath())
	}
	return owned, shared
}

func containerModelPath(model resolvedModel, target string) (mount, string) {
	if model.dir != "" {
		return mount{source: model.dir, target: target}, target
	}
	return mount{source: model.path, target: target + "/model"}, target + "/model"
}

func pythonRoot(python string) string {
	resolved := realPath(python)

	root := filepath.Dir(filepath.Dir(resolved))
	if root == "/" || root == "/usr" {
		return ""
	}
	return root
}

func envList(env map[string]string) []string {
	list := make([]string, 0, len(env))
	for _, key := range sortedKeys(env) {
		list = append(list, key+"="+env[key])
	}
	return list
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

const maxDeltaChunk = MaxDeltaBytes

func (m *Manager) Call(ctx context.Context, request CallRequest, auth Authorization, progress func(map[string]any)) (map[string]any, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	svc := m.services[request.ServiceID]
	switch {
	case svc == nil || svc.scope != auth.Scope || svc.state == "stopped" || svc.state == "failed" || svc.state == "stopping" || (svc.state == "ready" && svc.sessionEnded()):
		m.mu.Unlock()
		return nil, failf(CodeNotFound, false, "no running service %s on this agent", request.ServiceID)
	case svc.state == "starting":
		m.mu.Unlock()
		return nil, failf(CodeBusy, true, "the service %s is still loading", request.ServiceID)
	case svc.request.Runtime == "host" && !auth.Host:
		m.mu.Unlock()
		return nil, failf(CodeForbidden, false, "this agent is not granted host.run")
	case svc.request.Program.Predict.Concurrency == nil && svc.busy():

		m.mu.Unlock()
		return nil, failf(CodeBusy, true, "the service %s is answering another request", request.ServiceID)
	}
	operation, declared := svc.request.Program.Predict.Operation(request.Operation)
	if !declared || !contains(svc.operations, request.Operation) {
		m.mu.Unlock()
		return nil, failf(CodeOperationUnknown, false, "the program serves no operation %q", request.Operation)
	}
	if operation.Mode != ModeCall && operation.Mode != ModeStream {
		m.mu.Unlock()
		return nil, failf(CodeModeUnavailable, false, "operation %q is a %s operation, not call or stream", request.Operation, operation.Mode)
	}
	active, err := m.takeSlot(ctx, svc, request.RequestID)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	session, work, hold, interval := svc.session, svc.work, m.callHold, m.streamInterval
	m.mu.Unlock()

	callCtx, stopCall := context.WithCancelCause(ctx)
	defer stopCall(nil)
	go func() {
		select {
		case <-active.cancel:
			stopCall(errCallCancelled)
		case <-callCtx.Done():
		}
	}()

	var settled <-chan struct{}
	defer func() {
		if settled == nil {
			m.releaseSlot(svc, request.RequestID)
			return
		}
		select {
		case <-settled:
			m.releaseSlot(svc, request.RequestID)
		default:
			go func() {
				<-settled
				m.releaseSlot(svc, request.RequestID)
			}()
		}
	}()
	targets, err := m.outputTargets(operation.Output, request.OutputUploads)
	if err != nil {
		return nil, err
	}
	sharedOut := svc.request.Program.Predict.Concurrency != nil
	files, err := newCallFiles(callCtx, work, request.RequestID, m.dataFor(auth), sharedOut)
	if err == nil {
		files.uploads, files.client = targets, m.fileClient
	}
	if err == nil && svc.request.Runtime == "container" {
		files.own = m.containerUser.handOver
		if !sharedOut {
			err = files.own(filepath.Join(work, outDir))
		}
	}
	if err != nil {
		return nil, err
	}
	defer files.cleanup()
	input, err := files.materialize(operation.Input, request.Input)
	if err != nil {
		return nil, err
	}
	if err := files.ownWritten(); err != nil {
		return nil, err
	}

	var streamFields []string
	primaryField := ""
	if operation.Mode == ModeStream {
		streamFields, primaryField = StreamFields(operation.Output)
	}
	started := m.now()

	type streamDelta struct{ field, text string }
	var deltaMu, sendMu sync.Mutex
	var pending []streamDelta
	pendingBytes, seq := 0, 0
	kicked := map[string]bool{}
	flush := func() {
		sendMu.Lock()
		defer sendMu.Unlock()
		deltaMu.Lock()
		batch := pending
		pending, pendingBytes = nil, 0
		deltaMu.Unlock()
		for _, delta := range batch {
			text := delta.text
			for text != "" {
				chunk := text
				if len(chunk) > maxDeltaChunk {
					cut := maxDeltaChunk
					for cut > 0 && !utf8.RuneStart(chunk[cut]) {
						cut--
					}
					if cut == 0 {
						cut = maxDeltaChunk
					}
					chunk = chunk[:cut]
				}
				text = text[len(chunk):]
				seq++
				if progress != nil {
					progress(map[string]any{"requestId": request.RequestID, "seq": seq, "field": delta.field, "delta": chunk})
				}
			}
		}
	}

	streamed := map[string]*strings.Builder{}
	tooLong := map[string]bool{}
	kick := make(chan struct{}, 1)
	stopTicker := make(chan struct{})
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				flush()
			case <-kick:
				flush()
			case <-stopTicker:
				return
			}
		}
	}()
	result, settled, err := session.call(ctx, request.RequestID, request.Operation, input, 10*time.Minute, hold, active.cancel, func(chunk *ChunkFrame) error {
		if len(streamFields) == 0 {
			return failf(CodeProgramFailed, false, "the program streamed a chunk for %q, a call operation", request.Operation)
		}
		field, err := ChunkField(streamFields, primaryField, chunk)
		if err != nil {
			return failf(CodeProgramFailed, false, "operation %s: the program broke the protocol: %v", request.Operation, err)
		}
		deltaMu.Lock()
		if last := len(pending) - 1; last >= 0 && pending[last].field == field {
			pending[last].text += chunk.Delta
		} else {
			pending = append(pending, streamDelta{field: field, text: chunk.Delta})
		}
		pendingBytes += len(chunk.Delta)
		size := pendingBytes
		first := !kicked[field]
		kicked[field] = true
		deltaMu.Unlock()
		if size > maxPendingDelta {
			return failf(CodeProgramFailed, true, "the caller reads the stream too slowly: %d bytes wait", size)
		}
		if first || size >= maxDeltaChunk {
			select {
			case kick <- struct{}{}:
			default:
			}
		}
		if !tooLong[field] {
			text := streamed[field]
			if text == nil {
				text = &strings.Builder{}
				streamed[field] = text
			}
			if text.Len()+len(chunk.Delta) > MaxInlineFieldBytes {
				tooLong[field] = true
				delete(streamed, field)
			} else {
				text.WriteString(chunk.Delta)
			}
		}
		return nil
	})
	close(stopTicker)
	<-tickerDone
	flush()
	if err != nil {
		m.mu.Lock()
		stopped := svc.state != "ready"
		m.mu.Unlock()
		if stopped {
			return nil, failf(CodeNotFound, false, "the service %s was stopped during the request", request.ServiceID)
		}
		return nil, codeOf(err, CodeProgramFailed)
	}
	output, err := files.collect(operation.Output, result.Output)
	if err != nil {
		return nil, err
	}
	reply := CallResult{RequestID: request.RequestID, Output: output, DurationMS: m.now().Sub(started).Milliseconds(), Usage: result.Usage}
	reply.Output = fillStreamed(reply, streamFields, primaryField, streamed)
	encoded, err := json.Marshal(reply)
	if err != nil || len(encoded) > MaxControlFrameBytes-4096 || reply.Validate() != nil {
		return nil, failf(CodeProgramFailed, false, "the output exceeds %d bytes per field or one control frame", MaxInlineFieldBytes)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, failf(CodeProgramFailed, false, "the output is not JSON: %v", err)
	}
	return decoded, nil
}

func fillStreamed(reply CallResult, fields []string, primary string, streamed map[string]*strings.Builder) map[string]json.RawMessage {
	output := reply.Output
	order := make([]string, 0, len(fields))
	if primary != "" {
		order = append(order, primary)
	}
	for _, field := range fields {
		if field != primary {
			order = append(order, field)
		}
	}
	size := -1
	for _, field := range order {
		text := streamed[field]
		if _, present := output[field]; present || text == nil || text.Len() == 0 {
			continue
		}
		value, err := json.Marshal(text.String())
		if err != nil || compactJSONBytes(value) > MaxInlineFieldBytes {
			continue
		}
		if size < 0 {

			encoded, _ := json.Marshal(reply)
			size = len(encoded)
		}

		added := len(field) + len(value) + 4
		if size+added > MaxControlFrameBytes-4096 {
			continue
		}
		if output == nil {
			output = map[string]json.RawMessage{}
		}
		output[field] = value
		size += added
	}
	return output
}

const slotWait = 30 * time.Second

const maxPendingDelta = 4 << 20

const abandonedCallHold = time.Minute

func (m *Manager) takeSlot(ctx context.Context, svc *service, requestID string) (*activeRequest, error) {
	limit := svc.request.Program.Predict.MaxRequests()
	queueing := svc.request.Program.Predict.Concurrency != nil
	if _, taken := svc.requests[requestID]; taken {
		return nil, failf(CodeInputInvalid, false, "request %s is already running", requestID)
	}
	if svc.state != "ready" || svc.sessionEnded() {
		return nil, failf(CodeNotFound, false, "the service %s was stopped while the request waited", svc.id)
	}
	active := &activeRequest{id: requestID, cancel: make(chan struct{})}
	if svc.job == nil && len(svc.requests) < limit && len(svc.queue) == 0 {
		svc.grantLocked(active, m.now())
		return active, nil
	}
	switch {
	case !queueing:
		return nil, failf(CodeBusy, true, "the service %s is answering another request", svc.id)
	case len(svc.queue) >= 2*limit:
		return nil, failf(CodeBusy, true, "the service %s is answering %d requests, its maximum, and %d more wait: try again later", svc.id, len(svc.requests), len(svc.queue))
	case svc.queued(requestID) != nil:
		return nil, failf(CodeInputInvalid, false, "request %s is already waiting", requestID)
	}
	active.wakeup = make(chan struct{}, 1)
	svc.queue = append(svc.queue, active)
	timer := time.NewTimer(m.slotWait)
	defer timer.Stop()
	for {
		m.mu.Unlock()
		var failure error
		select {
		case <-active.wakeup:
		case <-timer.C:
			failure = failf(CodeBusy, true, "the service %s answers %d requests, its maximum, and none ended within %s: try again later", svc.id, limit, m.slotWait)
		case <-active.cancel:
			failure = failf(CodeProgramFailed, false, "the request was cancelled while it waited")
		case <-ctx.Done():
			failure = failf(CodeProgramFailed, true, "the request ended while it waited: %v", ctx.Err())
		}
		m.mu.Lock()
		granted := svc.requests[requestID] == active
		switch {
		case svc.state != "ready" || svc.sessionEnded():
			svc.dequeue(active)
			if granted {
				delete(svc.requests, requestID)
			}
			return nil, failf(CodeNotFound, false, "the service %s was stopped while the request waited", svc.id)
		case granted && failure == nil:
			return active, nil
		case granted:

			m.releaseSlotLocked(svc, requestID)
			return nil, failure
		case failure != nil:
			svc.dequeue(active)
			return nil, failure
		}
	}
}

func (svc *service) grantLocked(active *activeRequest, now time.Time) {
	if svc.requests == nil {
		svc.requests = map[string]*activeRequest{}
	}
	svc.requests[active.id] = active
	svc.lastUsed = now
}

func (m *Manager) releaseSlot(svc *service, id string) {
	m.mu.Lock()
	m.releaseSlotLocked(svc, id)
	m.mu.Unlock()
}

func (m *Manager) releaseSlotLocked(svc *service, id string) {
	delete(svc.requests, id)
	svc.lastUsed = m.now()
	if svc.state != "ready" || svc.sessionEnded() {
		svc.wake()
		return
	}
	limit := svc.request.Program.Predict.MaxRequests()
	for svc.job == nil && len(svc.requests) < limit && len(svc.queue) > 0 {

		next := svc.queue[0]
		svc.queue = svc.queue[1:]
		svc.grantLocked(next, m.now())
		next.signal()
	}
}

func (m *Manager) Cancel(serviceID, requestID string) (map[string]any, error) {
	if !serviceIDPattern.MatchString(serviceID) || !requestIDPattern.MatchString(requestID) {
		return nil, failf(CodeInputInvalid, false, "serviceId or requestId is invalid")
	}
	return map[string]any{"serviceId": serviceID, "requestId": requestID, "state": m.cancelActive(serviceID, requestID)}, nil
}

func (m *Manager) CancelJob(serviceID, jobID string) (map[string]any, error) {
	if !serviceIDPattern.MatchString(serviceID) || !jobIDPattern.MatchString(jobID) {
		return nil, failf(CodeInputInvalid, false, "serviceId or jobId is invalid")
	}
	return map[string]any{"serviceId": serviceID, "jobId": jobID, "state": m.cancelActive(serviceID, jobID)}, nil
}

func (m *Manager) cancelActive(serviceID, id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	svc := m.services[serviceID]
	if svc == nil {
		return "not_running"
	}
	active := svc.requests[id]
	if active == nil {
		active = svc.queued(id)
	}
	if active != nil {
		active.once.Do(func() { close(active.cancel) })
		return "cancelled"
	}
	return "not_running"
}

func (m *Manager) Stop(serviceID, reason string) map[string]any {
	m.stop(serviceID, reason, nil)
	return map[string]any{"serviceId": serviceID, "state": "stopped"}
}

func (m *Manager) stop(serviceID, reason string, condition func(*service) bool) bool {
	m.mu.Lock()
	svc := m.services[serviceID]
	if svc == nil || svc.state == "stopped" || svc.state == "failed" || svc.state == "stopping" || (condition != nil && !condition(svc)) {
		m.mu.Unlock()
		return false
	}
	starting := svc.state == "starting"
	svc.state, svc.stopReason = "stopping", reason
	svc.wake()
	session := svc.session
	m.mu.Unlock()

	m.endMedia(svc, reason)
	if session != nil {
		session.shutdown(10 * time.Second)
	}
	svc.cancel()
	if starting {
		<-svc.done
	}
	m.cleanup(svc)
	m.mu.Lock()
	svc.state, svc.stoppedAt = "stopped", m.now()
	m.mu.Unlock()
	m.logf("model service %s stopped (%s)", serviceID, reason)
	return true
}

func (m *Manager) Revoke(auth Authorization) {
	m.mu.Lock()
	ids := []string{}
	for id, svc := range m.services {
		if svc.scope == auth.Scope && (svc.state == "ready" || svc.state == "starting") && (!auth.Serve || (svc.request.Runtime == "host" && !auth.Host)) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.stop(id, "revoked", nil)
	}
}

func (m *Manager) cleanup(svc *service) {
	m.mu.Lock()
	container, socketDir, dir, cache, persistKey := svc.container, svc.socketDir, svc.dir, svc.metalCache, svc.persistKey
	svc.metalCache, svc.persistKey = metalCache{}, ""
	m.mu.Unlock()
	cache.remove()
	if container != "" && m.engine != "" {
		removeContainer(m.engine, container)
	}
	if persistKey != "" && m.persist != nil {

		m.persist.release(persistKey)
	}
	if socketDir != "" {
		_ = os.RemoveAll(socketDir)
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	if m.seat != nil {
		clearServiceFolders(m.seat.Workspace)
	}
}

func (m *Manager) socketDir(svc *service) string {
	sum := sha256.Sum256([]byte(svc.id + "/" + strconv.Itoa(svc.generation)))
	name := hex.EncodeToString(sum[:5])
	root := filepath.Join(m.state, "sock")
	if len(filepath.Join(root, name, "inner.sock")) > 100 {
		root = m.tempSocketRoot()
	}
	return filepath.Join(root, name)
}

func (m *Manager) tempSocketRoot() string {
	return filepath.Join(os.TempDir(), "beam-serve-"+strconv.Itoa(os.Getuid())+"-"+m.stateKey[:6])
}

func (m *Manager) removeStale() {
	_ = os.RemoveAll(filepath.Join(m.state, "services"))
	_ = os.RemoveAll(filepath.Join(m.state, "sock"))
	_ = os.RemoveAll(m.tempSocketRoot())
	removeMetalCaches(metalCachePrefix(m.stateKey))
	if m.engine == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	filters := [][]string{{"--filter", "label=beam.serve.state=" + m.stateKey}}
	if validLabelValue(m.agentID) {
		filters = append(filters, []string{"--filter", "label=beam.serve.agent=" + m.agentID})
	}
	ids := []string{}
	for _, filter := range filters {
		args := append([]string{"ps", "-aq", "--filter", "label=beam.serve=1"}, filter...)
		output, err := exec.CommandContext(ctx, m.engine, args...).Output()
		if err != nil {
			continue
		}
		ids = appendUnique(ids, strings.Fields(string(output))...)
	}
	for _, id := range ids {
		_ = exec.CommandContext(ctx, m.engine, "rm", "--force", id).Run()
	}
	if len(ids) > 0 {
		m.logf("model serving: removed %d container(s) a previous run of this agent left", len(ids))
	}
}

func (m *Manager) Status(serviceID string) map[string]any { return m.status("", serviceID) }

func (m *Manager) status(scope, serviceID string) map[string]any {
	m.mu.Lock()
	ids := make([]string, 0, len(m.services))
	for id, svc := range m.services {
		if svc.scope == scope && (serviceID == "" || id == serviceID) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	services := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		svc := m.services[id]
		state := svc.state
		if state == "ready" && svc.sessionEnded() {
			state = "failed"
		}
		entry := map[string]any{
			"serviceId": svc.id, "state": state, "runtime": svc.request.Runtime,
			"program":     map[string]any{"package": svc.request.Program.Package, "version": svc.request.Program.Version},
			"idleSeconds": svc.request.IdleSeconds, "memoryMiB": svc.memoryMiB,
		}
		if !svc.lastUsed.IsZero() {
			entry["lastUsedAt"] = svc.lastUsed.UTC().Format(time.RFC3339)
		}
		if svc.stopReason != "" {
			entry["stopReason"] = svc.stopReason
		}
		if svc.err != nil {
			entry["error"] = map[string]any{"code": svc.err.Code, "message": svc.err.Message}
		}
		if svc.job != nil {
			entry["job"] = svc.job.status()
		}
		if state == "ready" {
			entry["operations"] = append([]string{}, svc.operations...)
		}
		if lease, leased := m.leases[id]; leased && lease.scope == scope {
			entry["leaseExpiresAt"] = lease.until.UTC().Format(time.RFC3339Nano)
		}
		services = append(services, entry)
	}
	m.mu.Unlock()
	engine := ""
	if m.engine != "" {
		engine = filepath.Base(m.engine)
	}
	gpu := "none"
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		gpu = "apple-metal"
	}
	return map[string]any{
		"services": services,
		"runtimes": map[string]any{
			"container": map[string]any{"available": m.engine != "", "engine": engine, "gpu": m.containerGPU().kind},
			"host":      map[string]any{"available": hostRuntimeSupported(), "enabled": m.hostOK, "platform": hostPlatform(), "gpu": gpu},
		},
		"compute": m.compute.Map(),
	}
}

func (m *Manager) idleLoop() {
	ticker := time.NewTicker(m.idleEvery)
	defer ticker.Stop()
	for {
		select {
		case <-m.bg.Done():
			return
		case <-ticker.C:
			m.sweep()
		}
	}
}

func (m *Manager) idle(svc *service, now time.Time) bool {
	return svc.request.IdleSeconds != 0 && svc.state == "ready" && !svc.busy() && len(svc.queue) == 0 && svc.media == nil && now.Sub(svc.lastUsed) >= time.Duration(svc.request.IdleSeconds)*time.Second
}

func (m *Manager) sweep() {
	now := m.now()
	idle := []string{}
	m.mu.Lock()
	for id, svc := range m.services {
		switch svc.state {
		case "ready":
			if m.idle(svc, now) {
				idle = append(idle, id)
			}
		case "stopped", "failed":
			if !svc.stoppedAt.IsZero() && now.Sub(svc.stoppedAt) > stoppedRetention {
				delete(m.services, id)
			}
		}
	}
	m.mu.Unlock()
	for _, id := range idle {

		m.stop(id, "idle", func(svc *service) bool { return m.idle(svc, m.now()) })
	}
	m.sweepLeases(now)
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	ids := []string{}
	for id, svc := range m.services {
		if svc.state == "ready" || svc.state == "starting" {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) { defer wg.Done(); m.stop(id, "agent_stopped", nil) }(id)
	}
	wg.Wait()
	m.cancelBg()
}

func cloneMap(value map[string]any) map[string]any {
	copied := make(map[string]any, len(value))
	for key, item := range value {
		copied[key] = item
	}
	return copied
}
