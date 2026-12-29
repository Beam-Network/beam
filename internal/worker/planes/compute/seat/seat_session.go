package seat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const sessionFrameQueue = 4096

type interactiveRunner interface {
	Command(context.Context, computehost.SandboxExecution) (*exec.Cmd, func() error, error)
}

type seatSession struct {
	host   *seatHost
	frames chan []byte

	signals chan runseat.Message
	cancel  context.CancelFunc

	mu       sync.Mutex
	ready    bool
	stopping bool
	failed   bool

	failure *seatFailure
	round   int64

	steps  map[runcontrol.StepRef]map[stepPart]stepRequest
	merges map[mergeKey]mergeRequest
	grants []string

	lanes *laneSeat

	handoffs map[string]bool
}

type stepPart struct {
	scattered    bool
	index, count int64
}

func partOf(part *runcontrol.Part) stepPart {
	if part == nil {
		return stepPart{}
	}
	return stepPart{scattered: true, index: part.Index, count: part.Count}
}

type stepRequest struct {
	duty    string
	slot    *string
	part    *runcontrol.Part
	shards  []runcontrol.SeatPart
	outputs []runcontrol.OutputDeliveries
	peers   []runseat.Peer
}

func (s *seatSession) start(ctx context.Context) *seatFailure {
	host := s.host
	runner, ok := host.actions.Runner.(interactiveRunner)
	if !ok {
		return failf("sandbox_failed", false, "this Worker's sandbox runner cannot start session programs")
	}
	slot := host.seat.Slots[0]
	for _, name := range []string{"state", "outputs", "rpc"} {
		directory := filepath.Join(host.workspace, name)
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return failf("sandbox_failed", true, "%v", err)
		}
		if os.Getuid() == 0 {
			if err := os.Chown(directory, computehost.SandboxNobodyID, computehost.SandboxNobodyID); err != nil {
				return failf("sandbox_failed", true, "%v", err)
			}
		}
	}
	config := make(map[string]json.RawMessage, len(host.seat.Slots))
	for _, slot := range host.seat.Slots {
		config[slot.Slot] = slot.Config
		if len(slot.Config) == 0 {
			config[slot.Slot] = json.RawMessage("null")
		}
	}
	if err := computehost.WriteAtomicJSON(filepath.Join(host.workspace, "config.json"), config); err != nil {
		return failf("sandbox_failed", true, "%v", err)
	}
	session := host.seat.Session
	protocol := session.Protocol
	if protocol == "" {
		protocol = runcontrol.MemberRunProtocol
	}

	if lanesSeat(host.seat) {
		lanes, _, failure := host.attachLanes(ctx, s.fail)
		if failure != nil {
			return failure
		}
		s.lanes = lanes
	}
	started := false
	defer func() {
		if !started && s.lanes != nil {
			s.lanes.finish(ctx)
		}
	}()
	init := runcontrol.FrameInitMessage{
		Type: runcontrol.FrameInit, Protocol: protocol, RunID: host.seat.RunID, SeatID: host.seat.SeatID,
		Role: host.seat.Role, Permissions: nonNil(host.seat.Permissions), Steps: nonNil(session.Steps),
		Features: nonNil(session.Features), ConfigPath: "config.json", ConfigVersion: session.ConfigVersion,
		StateDirectory: "state", OutputDirectory: "outputs",
	}
	if s.lanes != nil {
		socket := runcontrol.SeatSocketPath
		init.SeatSocket = &socket
	}
	initFrame, err := runcontrol.EncodeFrame(init)
	if err != nil {
		return failf("internal_error", false, "encode init: %v", err)
	}
	s.frames = make(chan []byte, sessionFrameQueue)
	s.signals = make(chan runseat.Message, sessionFrameQueue)
	s.steps = map[runcontrol.StepRef]map[stepPart]stepRequest{}
	s.merges = map[mergeKey]mergeRequest{}
	s.frames <- initFrame
	for _, install := range host.seat.Install {
		digest, _ := computehost.NormalizedSHA256(install.Artifact.SHA256)
		frame, err := runcontrol.EncodeFrame(runcontrol.FrameVersionAvailableMessage{
			Type: runcontrol.FrameVersionAvailable, Object: install.Object, Version: install.Version,
			Path: runseat.ArtifactPath(digest), SHA256: digest, SizeBytes: install.Artifact.SizeBytes,
		})
		if err != nil {
			return failf("internal_error", false, "encode version.available: %v", err)
		}
		s.frames <- frame
	}

	rpc, err := computehost.NewHostRPC(host.spec, slotAction(host.seat, slot), host.workspace,
		computehost.HostRPCConfig{HTTPClient: host.actions.Config.HTTPClient, ControlHosts: host.actions.Config.ControlHosts})
	if err != nil {
		return failf("sandbox_failed", false, "%v", err)
	}
	programContext, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	go func() {
		if err := rpc.ServeFilesystem(programContext, filepath.Join(host.workspace, "rpc")); err != nil {
			log.Printf("run seat %s: host RPC stopped: %v", host.seat.SeatID, err)
		}
	}()
	if s.lanes != nil {
		go s.lanes.watch(programContext)
	}
	execution := host.sandbox(slot, host.workspace, 0)
	execution.Interactive = true
	command, removeContainer, err := runner.Command(programContext, execution)
	if err != nil {
		cancel()
		return failf("sandbox_failed", true, "%v", err)
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		cancel()
		return failf("sandbox_failed", true, "%v", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		cancel()
		return failf("sandbox_failed", true, "%v", err)
	}
	stderr := computehost.NewBoundedBuffer(64 << 10)
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		cancel()
		return failf("sandbox_failed", true, "start the session program: %v", err)
	}
	started = true
	go s.write(programContext, stdin)
	go s.process(programContext)
	go func() {
		failure := s.read(ctx, bufio.NewReaderSize(stdout, runcontrol.MaxFrameBytes+1))
		if failure != nil {
			cancel()
		}
		waitErr := command.Wait()
		cancel()
		if removeContainer != nil {
			if err := removeContainer(); err != nil {
				log.Printf("run seat %s: session container left running: %v", host.seat.SeatID, err)
			}
		}
		if s.lanes != nil {

			s.lanes.finish(ctx)
		}
		s.mu.Lock()
		stopping, failed, cause := s.stopping, s.failed, s.failure
		s.mu.Unlock()
		switch {
		case failed && cause != nil:

			host.end(cause)
			return
		case failure != nil:
		case failed:

			host.end(errors.New("the session program failed"))
			return
		case stopping:
			host.end(nil)
			return
		case ctx.Err() != nil:
			host.end(ctx.Err())
			return
		default:
			var exit *exec.ExitError
			if errors.As(waitErr, &exit) {
				failure = failf("action_exit_nonzero", false, "the session program exited: %v: %s", waitErr, stderr.String())
			} else {
				failure = failf("program_protocol_error", false, "the session program exited without a shutdown")
			}
		}
		host.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed", Failure: failure.failure()}}, false)
		host.end(failure)
	}()
	return nil
}

func nonNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

func (s *seatSession) write(ctx context.Context, stdin io.WriteCloser) {
	defer stdin.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-s.frames:
			if _, err := stdin.Write(append(frame, '\n')); err != nil {
				return
			}
		}
	}
}

func (s *seatSession) send(frame []byte) {
	select {
	case s.frames <- frame:
	default:
		log.Printf("run seat %s: the session program does not read its frames", s.host.seat.SeatID)
		s.mu.Lock()
		s.failed = true
		s.mu.Unlock()
		s.host.emit(context.Background(), runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed",
			Failure: failf("program_protocol_error", false, "the program does not read its frames").failure()}}, false)
		s.cancel()
	}
}

func (s *seatSession) read(ctx context.Context, reader *bufio.Reader) *seatFailure {
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return failf("program_protocol_error", false, "a frame exceeds %d bytes", runcontrol.MaxFrameBytes)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if failure := s.programFrame(ctx, append([]byte(nil), trimmed...)); failure != nil {
				return failure
			}
		}
		if err != nil {
			return nil
		}
	}
}

func (s *seatSession) programFrame(ctx context.Context, line []byte) *seatFailure {
	decoded, err := runcontrol.DecodeProgramFrame(line)
	if err != nil {
		return failf("program_protocol_error", false, "%v", err)
	}
	s.mu.Lock()
	ready, round := s.ready, s.round
	s.mu.Unlock()
	switch frame := decoded.(type) {
	case *runcontrol.FrameReadyMessage:
		if ready || frame.Protocol != runcontrol.MemberRunProtocol {
			return failf("program_protocol_error", false, "unexpected ready frame")
		}
		s.mu.Lock()
		s.ready = true
		s.mu.Unlock()
		protocol := runcontrol.MemberRunProtocol
		s.host.markReady(ctx, &protocol)
		return nil
	case *runcontrol.FrameLogMessage:
		message := frame.Message
		if len(message) > 512 {
			message = message[:512]
		}
		log.Printf("run seat %s: program %s: %s", s.host.seat.SeatID, frame.Level, message)
		return nil
	}
	if !ready {
		return failf("program_protocol_error", false, "a frame came before ready")
	}
	event := runseat.FrameEvent{Frame: json.RawMessage(line), Round: round}
	droppable := false

	var outputs []runcontrol.OutputDeliveries
	var peers []runseat.Peer
	switch frame := decoded.(type) {
	case *runcontrol.FrameStepResultMessage:
		s.mu.Lock()

		request, matched := s.steps[frame.StepRef][partOf(frame.Part)]
		if matched {
			if failure := resultOutputs(frame.Outputs, request); failure != nil {
				s.mu.Unlock()
				return failure
			}
		}
		if matched {
			delete(s.steps[frame.StepRef], partOf(frame.Part))
			if len(s.steps[frame.StepRef]) == 0 {
				delete(s.steps, frame.StepRef)
			}
		}
		event.Duty, event.Slot, event.Part, outputs, peers = request.duty, request.slot, request.part, request.outputs, request.peers
		if event.Duty == "contribute" {
			event.GrantIDs = nonNil(s.grants)
			s.grants = nil
		}
		s.mu.Unlock()
		if !matched {

			log.Printf("run seat %s: a step.result for %s/%d/%s matches no open step and part; dropped", s.host.seat.SeatID,
				frame.Phase, frame.Round, frame.StepID)
			return nil
		}

		for _, output := range frame.Outputs {
			artifact, failure := s.output(output.Port, output.Path)
			if failure != nil {
				return failure
			}
			artifact.Shard = output.Shard
			event.Artifacts = append(event.Artifacts, artifact)
		}
	case *runcontrol.FrameMergeResultMessage:
		artifact, failure := s.output(frame.Object, frame.Path)
		if failure != nil {
			return failure
		}
		event.Artifacts = []runseat.OutputArtifact{artifact}
		key := mergeKey{occurrence: frame.StepRef, nodeID: frame.NodeID}
		s.mu.Lock()
		request := s.merges[key]
		event.NodeID, event.ClosedSequence, event.Version = request.nodeID, request.closedSequence, request.version
		outputs, peers = request.outputs, request.peers
		delete(s.merges, key)
		s.mu.Unlock()
	case *runcontrol.FrameMetricsMessage:
		droppable = true
	case *runcontrol.FrameFailedMessage:
		s.mu.Lock()
		s.failed = true
		s.mu.Unlock()
		s.host.emit(ctx, runseat.Event{Kind: runseat.EventFrame, Frame: &event}, false)
		s.cancel()
		return nil
	case *runcontrol.FrameVersionInstalledMessage, *runcontrol.FrameScoreMessage:
	default:
		return failf("program_protocol_error", false, "unexpected program frame %T", decoded)
	}
	s.host.emit(ctx, runseat.Event{Kind: runseat.EventFrame, Frame: &event}, droppable)
	if result, ok := decoded.(*runcontrol.FrameStepResultMessage); ok && s.lanes != nil {

		s.lanes.roundDone(ctx, result.StepRef)
	}
	if len(outputs) > 0 {
		held := make(map[heldOutput]runcontrol.ArtifactDigest, len(event.Artifacts))
		for _, artifact := range event.Artifacts {
			held[heldKey(artifact.Port, artifact.Shard)] = artifact.Artifact
		}

		go func() {
			if err := s.host.deliver(ctx, held, outputs, peers); err != nil {
				log.Printf("run seat %s: deliver session outputs: %v", s.host.seat.SeatID, err)
			}
		}()
	}
	return nil
}

func resultOutputs(reported []runcontrol.FrameOutput, request stepRequest) *seatFailure {
	if request.duty != "contribute" {
		for _, output := range reported {
			if output.Shard != nil {
				return failf("program_protocol_error", false, "only a contribution by part names a shard (output %q of a %s duty)", output.Port, request.duty)
			}
		}
		return nil
	}
	port := reported[0].Port
	for _, output := range reported {
		if output.Port != port {
			return failf("program_protocol_error", false, "a contribution is reported on one port, the step's object (%q and %q reported)", port, output.Port)
		}
	}
	for _, delivery := range request.outputs {
		if delivery.Port != port {
			return failf("program_protocol_error", false, "a contribution is reported on the step's object %q, not on %q", delivery.Port, port)
		}
	}
	if len(request.shards) == 0 {
		if len(reported) != 1 || reported[0].Shard != nil {
			return failf("program_protocol_error", false, "a contribution reports exactly one output without a shard, on the step's object port (%d reported)", len(reported))
		}
		return nil
	}
	if len(reported) != len(request.shards) {
		return failf("program_protocol_error", false, "a contribution by part reports one output per part (%d parts, %d reported)", len(request.shards), len(reported))
	}
	for _, output := range reported {
		if output.Shard == nil || !slices.ContainsFunc(request.shards, func(part runcontrol.SeatPart) bool { return part.Shard == *output.Shard }) {
			return failf("program_protocol_error", false, "each output of a contribution by part names one of its step.open's shards")
		}
	}
	return nil
}

func (s *seatSession) output(port, path string) (runseat.OutputArtifact, *seatFailure) {
	file, err := jailPath(s.host.workspace, path)
	if err != nil {
		return runseat.OutputArtifact{}, failf("output_unavailable", false, "output %q: %v", path, err)
	}
	digest, size, mediaType, err := s.host.storeOutput(file, false)
	if err != nil {
		return runseat.OutputArtifact{}, failf("output_unavailable", false, "output %q: %v", path, err)
	}
	return runseat.OutputArtifact{Port: port, Path: path,
		Artifact: runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: size, MediaType: computehost.Fallback(mediaType, "application/octet-stream")}}, nil
}

func jailPath(root, relative string) (string, error) {
	path, err := computehost.SafeJoin(root, relative)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errors.New("file is unavailable")
	}
	if rel, relErr := filepath.Rel(resolvedRoot, resolved); relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes the seat workspace")
	}
	return resolved, nil
}

type mergeRequest struct {
	nodeID         string
	closedSequence int64
	version        *int64
	outputs        []runcontrol.OutputDeliveries
	peers          []runseat.Peer
}

type mergeKey struct {
	occurrence runcontrol.StepRef
	nodeID     string
}

func (s *seatSession) handle(ctx context.Context, message runseat.Message) {
	switch message.Type {
	case runseat.MessageSeatStreams:
		if s.lanes == nil {
			log.Printf("run seat %s: seat_streams for a seat without a seat socket; ignored", s.host.seat.SeatID)
			return
		}
		s.lanes.apply(ctx, message)
		return
	case runseat.MessageCloneExport, runseat.MessageCloneImport:
		s.handoff(ctx, message)
		return
	case runseat.MessageAuditExport:
		s.auditExport(ctx, message)
		return
	}
	if message.Type != runseat.MessageSessionSignal || message.SessionSignal == nil {
		log.Printf("run seat %s: %s ignored by a session seat", s.host.seat.SeatID, message.Type)
		return
	}
	select {
	case s.signals <- message:
	default:
		log.Printf("run seat %s: too many session signals wait for their artifacts", s.host.seat.SeatID)
		s.mu.Lock()
		s.failed = true
		s.mu.Unlock()
		s.host.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed",
			Failure: failf("program_protocol_error", false, "the session falls behind its signals").failure()}}, false)
		s.cancel()
	}
}

func (s *seatSession) process(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-s.signals:
			s.forward(ctx, *message.SessionSignal, message.Peers)
		}
	}
}

func (s *seatSession) forward(ctx context.Context, signal runcontrol.SessionSignal, peers []runseat.Peer) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, signal.Frame); err != nil {
		log.Printf("run seat %s: session signal is not JSON; dropped", s.host.seat.SeatID)
		return
	}
	decoded, err := runcontrol.DecodeHostFrame(compact.Bytes())
	if err != nil {
		log.Printf("run seat %s: session signal refused: %v", s.host.seat.SeatID, err)
		return
	}
	if open, ok := decoded.(*runcontrol.FrameStepOpenMessage); ok && s.lanes != nil && open.Phase == "round" {
		s.lanes.enterRound(ctx, open.Round)
	}
	deadline := time.Now().Add(seatInputWait)
	if open, ok := decoded.(*runcontrol.FrameStepOpenMessage); ok && open.DeadlineAt != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, *open.DeadlineAt); err == nil {
			deadline = parsed
		}
	}

	line := compact.Bytes()
	merge, merging := decoded.(*runcontrol.FrameMergeRequestMessage)
	unstaged := map[string]*seatFailure{}
	for _, entry := range signal.Artifacts {
		failure := s.host.stage(ctx, entry, peers, deadline)
		switch {
		case failure == nil:
		case ctx.Err() != nil:

			return
		case merging:
			unstaged[entry.Path] = failure
		case failure.late:

			log.Printf("run seat %s: a %T frame held back: %v", s.host.seat.SeatID, decoded, failure)
			return
		default:

			s.fail(ctx, failure)
			return
		}
	}
	if len(unstaged) > 0 {
		var failure *seatFailure
		if line, failure = s.dropUnstaged(ctx, merge, line, unstaged); failure != nil {
			s.fail(ctx, failure)
			return
		}
		if line == nil {
			log.Printf("run seat %s: merge.request %s/%d/%s: every contribution dropped, nothing to merge", s.host.seat.SeatID,
				merge.Phase, merge.Round, merge.StepID)
			return
		}
	}
	s.mu.Lock()
	switch frame := decoded.(type) {
	case *runcontrol.FrameInitMessage:
		s.mu.Unlock()
		log.Printf("run seat %s: init comes from the seat host; signal dropped", s.host.seat.SeatID)
		return
	case *runcontrol.FrameStepOpenMessage:

		if frame.Phase == "round" {
			for ref := range s.steps {
				if ref.Phase == "round" && ref.Round < frame.Round-1 {
					delete(s.steps, ref)
				}
			}
		}
		parts := s.steps[frame.StepRef]
		if parts == nil {
			parts = map[stepPart]stepRequest{}
			s.steps[frame.StepRef] = parts
		}
		parts[partOf(frame.Part)] = stepRequest{duty: frame.Duty, slot: frame.Slot, part: frame.Part, shards: frame.Shards,
			outputs: signal.Outputs, peers: peers}
		s.round = frame.Round
		s.host.setStatus(seatBusy)
	case *runcontrol.FrameMergeRequestMessage:
		s.merges[mergeKey{occurrence: frame.StepRef, nodeID: frame.NodeID}] = mergeRequest{nodeID: frame.NodeID, closedSequence: frame.ClosedSequence,
			version: frame.Version, outputs: signal.Outputs, peers: peers}
		s.host.setStatus(seatBusy)
	case *runcontrol.FrameStepClosedMessage:

		s.host.setStatus(seatIdle)
	case *runcontrol.FrameDataGrantedMessage:
		for _, grant := range frame.Grants {
			s.grants = append(s.grants, grant.GrantID)
		}
	case *runcontrol.FrameShutdownMessage:
		s.stopping = true
	}
	s.mu.Unlock()
	s.send(line)
}

func (s *seatSession) dropUnstaged(ctx context.Context, merge *runcontrol.FrameMergeRequestMessage, line []byte,
	unstaged map[string]*seatFailure) ([]byte, *seatFailure) {
	var fields map[string]json.RawMessage
	var contributions []json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return nil, failf("internal_error", false, "merge.request: %v", err)
	}
	if err := json.Unmarshal(fields["contributions"], &contributions); err != nil || len(contributions) != len(merge.Contributions) {
		return nil, failf("internal_error", false, "merge.request contributions: %v", err)
	}
	kept := make([]json.RawMessage, 0, len(contributions))
	for index, contribution := range merge.Contributions {
		if _, dropped := unstaged[contribution.Path]; !dropped {
			kept = append(kept, contributions[index])
		}
	}
	if len(kept) == 0 && merge.NodeID != "" {
		return nil, failf("input_unavailable", true, "merge node %s has no contribution left to merge: %s", merge.NodeID,
			unstaged[merge.Contributions[0].Path].Error())
	}
	for _, contribution := range merge.Contributions {
		failure, dropped := unstaged[contribution.Path]
		if !dropped {
			continue
		}
		log.Printf("run seat %s: merge.request %s/%d/%s: contribution %d of seat %s dropped: %v", s.host.seat.SeatID, merge.Phase, merge.Round,
			merge.StepID, contribution.ContributionSequence, contribution.SeatID, failure)
		s.host.emit(ctx, runseat.Event{Kind: runseat.EventContributionDropped, ContributionDropped: &runcontrol.ContributionDropped{
			StepRef: merge.StepRef, SeatID: s.host.seat.SeatID, NodeID: merge.NodeID, ContributionSequence: contribution.ContributionSequence,
			Item: contribution.Item, Contributor: contribution.SeatID, Cause: runcontrol.DropInputUnavailable, Detail: failure.Error()}}, false)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, failf("internal_error", false, "merge.request contributions: %v", err)
	}
	fields["contributions"] = encoded
	if line, err = json.Marshal(fields); err != nil {
		return nil, failf("internal_error", false, "merge.request: %v", err)
	}
	return line, nil
}

func (s *seatSession) stop(ctx context.Context, stop runcontrol.SeatStop) {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	grace := min(max(stop.GraceSeconds, 0), runcontrol.MaxCancelGraceSeconds)
	frame, err := runcontrol.EncodeFrame(runcontrol.FrameShutdownMessage{Type: runcontrol.FrameShutdown,
		Reason: stop.Reason, GraceSeconds: grace})
	if err != nil {
		log.Printf("run seat %s: encode shutdown: %v", s.host.seat.SeatID, err)
		s.cancel()
		return
	}
	s.send(frame)
	time.AfterFunc(time.Duration(grace)*time.Second, s.cancel)
}

func (s *seatSession) kill() { s.cancel() }

func (s *seatSession) fail(ctx context.Context, failure *seatFailure) {
	log.Printf("run seat %s: %s", s.host.seat.SeatID, failure.Error())
	s.mu.Lock()
	already := s.failed
	if !already {
		s.failed, s.failure = true, failure
	}
	cancel := s.cancel
	s.mu.Unlock()
	if already {
		if cancel != nil {
			cancel()
		}
		return
	}
	s.host.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed", Failure: failure.failure()}}, false)
	if cancel != nil {
		cancel()
	}
}
