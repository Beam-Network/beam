package seat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

const (
	seatProgressInterval = 10 * time.Second

	seatInputWait = 10 * time.Minute
)

const (
	seatStarting = "starting"
	seatReady    = "ready"
	seatBusy     = "busy"
	seatIdle     = "idle"
	seatDraining = "draining"
)

var seatNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

type ExchangeTransport interface {
	Dial(context.Context, string, string, circuit.OpenRequest) (*circuit.Conn, error)
	AcceptFor(context.Context, string, string) (*circuit.Conn, error)
}

type SeatConfig struct {
	computehost.Config

	Transport func() ExchangeTransport

	ServeMounts func() serve.ServeMounter

	Lanes func() lanes.LaneHost
}

type SeatHandler struct {
	actions   *computehost.Handler
	transport func() ExchangeTransport
	serve     func() serve.ServeMounter
	lanes     func() lanes.LaneHost
	exchange  *workerExchange
}

func NewSeatHandler(config SeatConfig) (*SeatHandler, error) {

	actions, err := computehost.NewHandler(config.Config, config.RequirePublisherSignature && !config.ActionRuntimeUnsigned)
	if err != nil {
		return nil, err
	}
	return &SeatHandler{actions: actions, transport: config.Transport, serve: config.ServeMounts, lanes: config.Lanes, exchange: newWorkerExchange()}, nil
}

func (h *SeatHandler) Kind() domain.Kind { return domain.KindRunSeat }

func (h *SeatHandler) Validate(spec domain.Spec) error {
	seat, err := computehost.DecodeSeat(spec)
	if err != nil {
		return err
	}
	return h.validate(spec, seat)
}

func (h *SeatHandler) validate(spec domain.Spec, seat runseat.Seat) error {
	if seat.RunID == "" || seat.SeatID == "" || !seatNamePattern.MatchString(seat.AttemptID) {
		return errors.New("run seat requires a run, a seat and a valid attempt id")
	}
	switch seat.Lifetime {
	case "task":
		if seat.Session != nil {
			return errors.New("a task seat has no session")
		}
	case "session":
		if seat.Session == nil {
			return errors.New("a session seat requires its session")
		}
	default:
		return fmt.Errorf("unsupported run seat lifetime %q", seat.Lifetime)
	}
	if len(seat.Slots) == 0 || len(seat.Slots) > runcontrol.MaxSlotsPerRole {
		return fmt.Errorf("run seat requires 1 to %d slots", runcontrol.MaxSlotsPerRole)
	}
	if seat.Serve != nil {

		if h.serve == nil || h.serve() == nil {
			return fmt.Errorf("%s this Worker does not serve (run.serve)", runseat.PolicyRefused)
		}
		if seat.Lifetime != "session" {
			return errors.New("a serve seat is a session seat")
		}
		if err := seat.Serve.Validate(seat.Slots); err != nil {
			return err
		}
		if seat.Slots[0].Sandbox.Runtime != computehost.SandboxOCI {
			return fmt.Errorf("%s a serve seat runs in a container", runseat.PolicyRefused)
		}

		if lanesSeat(seat) && seat.Serve.Shard == nil && !seat.Serve.Head {
			return errors.New("a serve seat holds a seat socket only as a slice of a sharded role (its offer seat's shard) or as a split serve's head")
		}
		if seat.Serve.Head && !lanesSeat(seat) {
			return errors.New("a split serve's head reaches its slices over lanes: its role has the seat-socket feature")
		}
		if seat.Serve.Granted() && lanesSeat(seat) {
			return errors.New("serve_invalid: a model read with a serve grant is served whole: its seat holds no seat socket")
		}
	}
	seen := make(map[string]struct{}, len(seat.Slots))
	for _, slot := range seat.Slots {
		if _, duplicate := seen[slot.Slot]; slot.Slot == "" || duplicate {
			return errors.New("run seat slots must be named once each")
		}
		seen[slot.Slot] = struct{}{}
		if slot.Sandbox.Runtime != computehost.SandboxOCI && slot.Sandbox.Runtime != computehost.SandboxWASI {

			return fmt.Errorf("run seat slot %q: a Worker seat runs an OCI or WASI descriptor, not %q", slot.Slot, slot.Sandbox.Runtime)
		}
		if slot.RegistryArtifact.URL == "" || len(slot.RegistryArtifact.Headers) > 0 {
			return fmt.Errorf("run seat slot %q: the run descriptor needs a plain signed download URL", slot.Slot)
		}
		if err := h.actions.Validate(spec, slotAction(seat, slot)); err != nil {
			return fmt.Errorf("run seat slot %q: %w", slot.Slot, err)
		}
		if err := h.actions.VerifySlotSignature(slot); err != nil {
			return fmt.Errorf("%s run seat slot %q: %w", runseat.PolicyRefused, slot.Slot, err)
		}

		if !slot.ImagePull && seat.Serve == nil {
			if err := h.actions.EnsureImage(context.Background(), slot.Sandbox, false); err != nil {
				return fmt.Errorf("%s run seat slot %q: %w", runseat.PolicyRefused, slot.Slot, err)
			}
		}
	}
	if err := h.validateLanes(seat); err != nil {
		return err
	}
	if seat.Session != nil {

		first := seat.Slots[0]
		for _, slot := range seat.Slots[1:] {
			if slot.ArtifactSHA256 != first.ArtifactSHA256 || slot.Entrypoint != first.Entrypoint ||
				slot.Sandbox.Runtime != first.Sandbox.Runtime || slot.Sandbox.OCIImage != first.Sandbox.OCIImage ||
				!slices.Equal(slot.Sandbox.Command, first.Sandbox.Command) {
				return errors.New("the slots of a session seat must run one program")
			}
		}
	}
	for _, install := range seat.Install {
		if _, err := computehost.NormalizedSHA256(install.Artifact.SHA256); err != nil || install.Object == "" {
			return errors.New("run seat install requires an object and an artifact SHA-256")
		}
	}
	return nil
}

func slotAction(seat runseat.Seat, slot runseat.SlotAction) contracts.ActionExecution {
	registry := slot.RegistryArtifact
	registry.PublisherPublicKey, registry.PublisherSignature = "", ""
	return contracts.ActionExecution{
		TaskID: seat.AttemptID + "/" + slot.Slot, ActionPackageName: slot.Package, ActionVersion: slot.Version,
		Entrypoint: slot.Entrypoint, ArtifactSHA256: slot.ArtifactSHA256, TimeoutSeconds: slot.TimeoutSeconds,
		RegistryArtifact: &registry, Sandbox: slot.Sandbox, HostRPCMethods: runseat.SlotHostRPCMethods,
		MemoryBytes: seat.MemoryBytes, SHMBytes: seat.SHMBytes, ImagePull: slot.ImagePull,
	}
}

func (h *SeatHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	seat, err := computehost.DecodeSeat(spec)
	if err != nil {
		return domain.Result{}, err
	}
	if err := h.validate(spec, seat); err != nil {
		return domain.Result{}, err
	}
	scratch := h.actions.Config.ScratchRoot
	host := &seatHost{
		actions: h.actions, spec: spec, seat: seat,
		directory: runseat.SeatDirectory(scratch, seat.AttemptID),
		workspace: runseat.WorkspaceDirectory(scratch, seat.AttemptID),
		inbox:     runseat.InboxDirectory(scratch, seat.AttemptID),
		exchange:  h.exchange,
		done:      make(chan struct{}),
	}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if h.transport != nil {
		host.transport = h.transport()
	}
	if h.serve != nil {
		host.serveMounts = h.serve()
	}
	if h.lanes != nil {
		host.lanes = h.lanes()
	}
	return host.run(ctx)
}

type seatFailure struct {
	code      string
	detail    string
	retryable bool

	late bool
}

func (f *seatFailure) Error() string { return f.code + ": " + f.detail }

func failf(code string, retryable bool, format string, args ...any) *seatFailure {
	return &seatFailure{code: code, detail: fmt.Sprintf(format, args...), retryable: retryable}
}

func (f *seatFailure) failure() *runcontrol.Failure {
	detail := computehost.TruncateDetail(f.detail)
	return &runcontrol.Failure{Code: f.code, Detail: &detail}
}

func (f *seatFailure) taskFailure() *runcontrol.TaskFailure {
	detail := computehost.TruncateDetail(f.detail)
	return &runcontrol.TaskFailure{Code: f.code, Detail: &detail, Retryable: f.retryable}
}

type seatState struct {
	Handled int64              `json:"handled"`
	LastSeq int64              `json:"last_seq"`
	Ready   bool               `json:"ready"`
	Running *runningInvocation `json:"running,omitempty"`
	Events  []runseat.Event    `json:"events"`
}

type runningInvocation struct {
	runcontrol.StepRef
	InvocationID string `json:"invocation_id"`
}

type seatLifetime interface {
	start(ctx context.Context) *seatFailure
	handle(ctx context.Context, message runseat.Message)

	stop(ctx context.Context, stop runcontrol.SeatStop)

	kill()

	fail(ctx context.Context, failure *seatFailure)
}

type seatHost struct {
	actions   *computehost.Handler
	spec      domain.Spec
	seat      runseat.Seat
	directory string
	workspace string
	inbox     string
	artifacts string
	transport ExchangeTransport

	exchange *workerExchange

	serveMounts serve.ServeMounter

	lanes lanes.LaneHost

	entrypoints map[string]string

	models map[string]map[string]string

	modelClient *http.Client

	modelLeases  []func()
	modelFolders []string
	modelsUnlock func()
	installed    map[string]int64
	gpuDevices   []string
	gpuLocks     string
	releaseGPU   func()
	lifetime     seatLifetime

	restored bool

	quota  scratchQuota
	staged stagedInputs

	mu          sync.Mutex
	state       seatState
	status      string
	running     string
	windowBytes int
	lastReport  time.Time

	receipts []runseat.Receipt

	calls       int64
	reservation string

	limitsPending *runseat.SeatResize
	limitsRunning bool

	live liveProgress

	endOnce sync.Once
	done    chan struct{}
	endErr  error
}

func (s *seatHost) run(ctx context.Context) (domain.Result, error) {
	if err := s.prepare(); err != nil {
		return domain.Result{}, err
	}
	if s.restored && runsContainers(s.seat) {

		if err := s.actions.RemoveWorkloadContainers(ctx, s.spec.WorkloadID, s.spec.AttemptID); err != nil {
			return domain.Result{}, failf("sandbox_failed", true, "remove the containers of the seat's earlier process: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.exchange.attach(ctx, s.transport, s)
	s.report(ctx, true)
	if s.state.Running != nil {

		running := *s.state.Running
		s.setRunning(nil)
		s.emit(ctx, runseat.Event{Kind: runseat.EventTaskResult, TaskResult: &runseat.TaskResult{
			StepRef: running.StepRef, InvocationID: running.InvocationID, Outputs: []runcontrol.PortArtifact{},
			Metrics: map[string]float64{},
			Failure: failf("sandbox_failed", true, "the seat host restarted during the invocation").taskFailure(),
		}}, false)
	}

	defer func() { s.releaseModels(ctx.Err() == nil) }()
	if failure := s.setUp(ctx); failure != nil {
		s.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed", Failure: failure.failure()}}, false)
		return s.result(), failure
	}
	defer s.releaseGPUs()
	if s.seat.Serve != nil {
		s.lifetime = &seatServe{host: s, serve: *s.seat.Serve, mounter: s.serveMounts}
	} else if s.seat.Lifetime == "session" {
		s.lifetime = &seatSession{host: s}
	} else {
		s.lifetime = &seatTasks{host: s}
	}
	if failure := s.lifetime.start(ctx); failure != nil {
		s.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed", Failure: failure.failure()}}, false)
		return s.result(), failure
	}

	go s.watchScratch(ctx)
	ticker := time.NewTicker(computehost.SeatInboxInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.lifetime.kill()
			return s.result(), ctx.Err()
		case <-s.done:
			s.trimAcknowledged()
			return s.result(), s.endErr
		case <-ticker.C:
		}
		s.trimAcknowledged()
		for {
			signal, ok := s.nextSignal()
			if !ok {
				break
			}
			if signal.Message != nil {
				s.handle(ctx, *signal.Message)
			}
			s.markHandled(signal.Sequence)
		}
		s.flushReceipts(ctx)
		s.report(ctx, false)
	}
}

func runsContainers(seat runseat.Seat) bool {
	return slices.ContainsFunc(seat.Slots, func(slot runseat.SlotAction) bool { return slot.Sandbox.Runtime == computehost.SandboxOCI })
}

func (s *seatHost) prepare() error {
	for _, directory := range []string{s.directory, s.workspace, s.inbox, s.artifacts} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
	}
	if os.Getuid() == 0 {

		for _, directory := range []string{s.workspace, s.artifacts} {
			if err := os.Chown(directory, computehost.SandboxNobodyID, computehost.SandboxNobodyID); err != nil {
				return err
			}
		}
	}
	s.status = seatStarting
	encoded, err := os.ReadFile(filepath.Join(s.directory, "host.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(encoded, &s.state); err != nil {
		return fmt.Errorf("restore run seat state: %w", err)
	}
	s.restored = true
	for _, event := range s.state.Events {
		s.windowBytes += eventBytes(event)
	}
	return nil
}

func (s *seatHost) setUp(ctx context.Context) *seatFailure {
	s.entrypoints = make(map[string]string, len(s.seat.Slots))
	for _, slot := range s.seat.Slots {

		entrypoint, err := s.actions.Resolve(ctx, slotAction(s.seat, slot), false)
		if err != nil {
			return failf("artifact_unavailable", true, "slot %s: %v", slot.Slot, err)
		}
		s.entrypoints[slot.Slot] = entrypoint

		if s.seat.Serve != nil {
			continue
		}
		if err := s.actions.EnsureImage(ctx, slot.Sandbox, slot.ImagePull); err != nil {
			return failf("sandbox_failed", !errors.Is(err, computehost.ErrImageNotPulled), "slot %s: %v", slot.Slot, err)
		}
	}

	if s.seat.Serve == nil {
		if failure := s.fetchModels(ctx); failure != nil {
			return failure
		}
	}
	s.installed = make(map[string]int64, len(s.seat.Install))
	for _, install := range s.seat.Install {
		if _, failure := s.fetchArtifact(ctx, install.Artifact, s.seat.Peers, time.Now().Add(seatInputWait)); failure != nil {
			return failure
		}
		if version, ok := s.installed[install.Object]; !ok || install.Version > version {
			s.installed[install.Object] = install.Version
		}
	}
	if s.spec.Resources.GPUCount > 0 {
		devices, release, err := s.actions.LockGPUs(s.spec.Resources.GPUCount)
		if err != nil {
			return failf("sandbox_failed", true, "%v", err)
		}
		s.gpuLocks, s.gpuDevices, s.releaseGPU = s.actions.Config.GPULockDirectory, devices, release
	}
	return nil
}

func (s *seatHost) releaseGPUs() {
	if s.releaseGPU != nil {
		s.releaseGPU()
	}
}

func (s *seatHost) sandbox(slot runseat.SlotAction, workspace string, timeout time.Duration) computehost.SandboxExecution {
	config := s.actions.Config
	memoryLimitMB, memoryBytes, shmBytes := config.MemoryLimitMB, s.seat.MemoryBytes, s.seat.SHMBytes
	if reserved := s.spec.Resources.MemoryBytes; reserved > 0 {
		memoryBytes, shmBytes = min(memoryBytes, reserved), min(shmBytes, reserved)
	}
	if memoryBytes > 0 {
		memoryLimitMB = (memoryBytes + 1<<20 - 1) >> 20
	}
	root, relative := computehost.CodeRoot(s.entrypoints[slot.Slot], slot.Entrypoint)
	return computehost.SandboxExecution{Sandbox: slot.Sandbox, Entrypoint: s.entrypoints[slot.Slot], ActionRoot: root, ActionEntrypoint: relative,
		Workspace: workspace, Timeout: timeout, MemoryLimitMB: memoryLimitMB, CPUMillis: max(s.spec.Resources.CPUMillis, 100),
		OutputLimit: config.OutputLimitBytes, GPUDevices: s.gpuDevices, GPULockDirectory: s.gpuLocks,
		SHMBytes: shmBytes, WorkloadID: s.spec.WorkloadID, AttemptID: s.spec.AttemptID, Models: s.modelMounts(slot),
		ScratchLimit: s.scratchLimit()}
}

func (s *seatHost) slot(name string) (runseat.SlotAction, bool) {
	for _, slot := range s.seat.Slots {
		if slot.Slot == name {
			return slot, true
		}
	}
	return runseat.SlotAction{}, false
}

func (s *seatHost) handle(ctx context.Context, message runseat.Message) {
	switch message.Type {
	case runseat.MessageSeatStop:
		if message.SeatStop == nil {
			log.Printf("run seat %s: seat_stop without its message", s.seat.SeatID)
			return
		}
		s.setStatus(seatDraining)
		s.lifetime.stop(ctx, *message.SeatStop)
	case runseat.MessageTaskInvoke, runseat.MessageTaskCancel, runseat.MessageTaskStop, runseat.MessageSessionSignal, runseat.MessageSeatStreams,
		runseat.MessageCloneExport, runseat.MessageCloneImport, runseat.MessageAuditExport:
		s.lifetime.handle(ctx, message)
	case runseat.MessageSeatResize:
		if message.SeatResize == nil {
			log.Printf("run seat %s: seat_resize without its request", s.seat.SeatID)
			return
		}
		s.resize(ctx, *message.SeatResize)
	case runseat.MessageModelsGrant:

	case runseat.MessageHoldArtifact:
		if message.HoldArtifact == nil {
			log.Printf("run seat %s: hold_artifact without its artifact", s.seat.SeatID)
			return
		}
		if err := s.holdArtifact(*message.HoldArtifact); err != nil {
			log.Printf("run seat %s: hold artifact %s: %v", s.seat.SeatID, message.HoldArtifact.SHA256, err)
		}
	default:
		log.Printf("run seat %s: unknown signal message %q", s.seat.SeatID, message.Type)
	}
}

func (s *seatHost) end(err error) {
	s.endOnce.Do(func() {
		s.endErr = err
		close(s.done)
	})
}

func (s *seatHost) nextSignal() (runseat.Signal, bool) {
	s.mu.Lock()
	sequence := s.state.Handled + 1
	s.mu.Unlock()
	path := filepath.Join(s.inbox, runseat.InboxMessageName(sequence))
	encoded, err := os.ReadFile(path)
	if err != nil {
		return runseat.Signal{}, false
	}
	var signal runseat.Signal
	if err := json.Unmarshal(encoded, &signal); err != nil || signal.Sequence != sequence {

		log.Printf("run seat %s: signal %d is invalid; skipped", s.seat.SeatID, sequence)
		return runseat.Signal{Sequence: sequence}, true
	}
	return signal, true
}

func (s *seatHost) markHandled(sequence int64) {
	s.mu.Lock()
	s.state.Handled = sequence
	s.persistLocked()
	s.mu.Unlock()
	_ = os.Remove(filepath.Join(s.inbox, runseat.InboxMessageName(sequence)))
}

func (s *seatHost) setStatus(status string) {
	s.mu.Lock()
	s.status = status
	s.lastReport = time.Time{}
	s.mu.Unlock()
}

func (s *seatHost) setRunning(running *runningInvocation) {
	s.mu.Lock()
	s.state.Running = running
	s.running = ""
	if running != nil {
		s.running = running.InvocationID
	}
	if s.live.latest != nil && s.live.latest.InvocationID != s.running {
		s.clearProgressLocked()
	}
	s.lastReport = time.Time{}
	s.persistLocked()
	s.mu.Unlock()
}

func (s *seatHost) markReady(ctx context.Context, protocol *string) {
	s.mu.Lock()
	already := s.state.Ready
	s.state.Ready = true
	if s.status == seatStarting {
		s.status = seatReady
	}
	s.mu.Unlock()
	if !already {
		installed := s.installed
		if installed == nil {
			installed = map[string]int64{}
		}
		s.emit(ctx, runseat.Event{Kind: runseat.EventReady, Ready: &runseat.Ready{Protocol: protocol, Installed: installed}}, false)
	}
}

func (s *seatHost) emit(ctx context.Context, event runseat.Event, droppable bool) {
	for {
		s.mu.Lock()
		s.trimAcknowledgedLocked()
		event.Seq = s.state.LastSeq + 1
		event.At = time.Now().UTC().Format(time.RFC3339Nano)
		size := eventBytes(event)
		if s.windowBytes+size <= runseat.MaxWindowBytes || len(s.state.Events) == 0 || ctx.Err() != nil {
			s.state.LastSeq = event.Seq
			s.state.Events = append(s.state.Events, event)
			s.windowBytes += size
			s.persistLocked()
			s.mu.Unlock()
			s.report(ctx, true)
			return
		}
		s.mu.Unlock()
		if droppable {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(computehost.SeatInboxInterval):
		}
	}
}

func eventBytes(event runseat.Event) int {
	encoded, _ := json.Marshal(event)
	return len(encoded) + 1
}

func (s *seatHost) trimAcknowledged() {
	s.mu.Lock()
	s.trimAcknowledgedLocked()
	s.mu.Unlock()
}

func (s *seatHost) trimAcknowledgedLocked() {
	ack := readSeatAck(s.inbox)
	kept := 0
	for kept < len(s.state.Events) && s.state.Events[kept].Seq <= ack {
		s.windowBytes -= eventBytes(s.state.Events[kept])
		kept++
	}
	if kept == 0 {
		return
	}
	s.state.Events = append([]runseat.Event(nil), s.state.Events[kept:]...)
	s.lastReport = time.Time{}
	s.persistLocked()
}

func readSeatAck(inbox string) int64 {
	encoded, err := os.ReadFile(filepath.Join(inbox, runseat.InboxAckName))
	if err != nil {
		return 0
	}
	ack, _ := strconv.ParseInt(strings.TrimSpace(string(encoded)), 10, 64)
	return ack
}

func (s *seatHost) persistLocked() {
	if err := computehost.WriteAtomicJSON(filepath.Join(s.directory, "host.json"), s.state); err != nil {
		log.Printf("run seat %s: save state: %v", s.seat.SeatID, err)
	}
}

func (s *seatHost) report(ctx context.Context, force bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	released := s.releaseLiveLocked()
	if !force && !released && !s.lastReport.IsZero() && time.Since(s.lastReport) < seatProgressInterval {
		return
	}
	s.lastReport = time.Now()
	events := s.state.Events
	if events == nil {
		events = []runseat.Event{}
	}
	encoded, _ := json.Marshal(events)
	outputs := map[string]string{
		runseat.ProgressStatus: s.status, runseat.ProgressRunning: s.running,
		runseat.ProgressInbox: strconv.FormatInt(s.state.Handled, 10), runseat.ProgressEvents: string(encoded),
	}
	if s.seat.Serve != nil {
		outputs[runseat.ProgressCalls] = strconv.FormatInt(s.calls, 10)
	}
	if s.reservation != "" {
		outputs[domain.ProgressReservation] = s.reservation
	}
	if s.live.released != nil {
		live, _ := json.Marshal(s.live.released)
		outputs[runseat.ProgressLive] = string(live)
	}
	workloadprogress.Report(ctx, outputs)
}

func (s *seatHost) result() domain.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	events := s.state.Events
	if events == nil {
		events = []runseat.Event{}
	}
	encoded, _ := json.Marshal(events)
	return domain.Result{Outputs: map[string]string{runseat.ResultEvents: string(encoded)}}
}
