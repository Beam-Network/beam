package lanes

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type LaneHost interface {
	AttachLanes(ctx context.Context, attach runseat.LaneAttach) error

	ApplyLanes(ctx context.Context, streams runseat.LaneStreams) error

	MountLanes(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneMount, error)

	LaneState(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneState, error)

	DetachLanes(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneState, error)

	ExportState(ctx context.Context, handoff runseat.LaneHandoff) (string, error)

	ImportState(ctx context.Context, handoff runseat.LaneHandoff) error

	ExportAudit(ctx context.Context, audit runseat.LaneAudit) (runseat.LaneAuditExported, error)
}

var laneInHostCarriers = []string{runstream.CarrierInHost, runstream.CarrierCircuit}

type SeatLanes struct {
	scratch     string
	nodeID      string
	circuits    func() LaneCircuits
	directories *SeatDirectories

	mu   sync.Mutex
	runs map[string]*workerRun

	server host.WorkspaceServer
}

func NewSeatLanes(scratchRoot, nodeID string, circuits func() LaneCircuits, directories *SeatDirectories) (*SeatLanes, error) {
	absolute, err := filepath.Abs(scratchRoot)
	if err != nil {
		return nil, err
	}
	if nodeID == "" {
		return nil, errors.New("the lane host needs the Worker's node id")
	}
	if directories == nil {
		return nil, errors.New("the lane host needs its seat directory fetcher")
	}
	return &SeatLanes{scratch: absolute, nodeID: nodeID, circuits: circuits, directories: directories, runs: map[string]*workerRun{}}, nil
}

type SeatDirectories struct {
	fetcher *runstream.DirectoryFetcher
	hosts   []string
}

func NewSeatDirectories(client *http.Client, allowedHosts []string) *SeatDirectories {
	return &SeatDirectories{hosts: append([]string(nil), allowedHosts...),
		fetcher: runstream.NewDirectoryFetcher(runstream.DirectoryFetcherConfig{Client: host.RestrictedHTTPClient(client, allowedHosts)})}
}

func (d *SeatDirectories) fetch(ctx context.Context, message runcontrol.SeatStreams) (*runcontrol.RunDirectory, []byte, error) {
	refuse := func(err error) (*runcontrol.RunDirectory, []byte, error) {
		log.Printf("seat %s: seat directory of epoch %d refused: %v", message.SeatID, message.Epoch, err)
		return nil, nil, fmt.Errorf("the seat directory of epoch %d: %w", message.Epoch, err)
	}
	ref := message.Directory
	if err := host.ValidateCapabilityEndpoint(ref.URL, d.hosts); err != nil {
		return refuse(err)
	}
	fetched, err := d.fetcher.Fetch(ctx, runstream.DirectoryRef{SHA256: ref.SHA256, SizeBytes: ref.SizeBytes, URL: ref.URL})
	if err != nil {
		return refuse(err)
	}
	directory, issues := runcontrol.SeatDirectoryIssues(message, fetched.Bytes)
	if len(issues) > 0 {
		return refuse(&runcontrol.ValidationError{Issues: issues})
	}
	if fetched.Fetched {
		log.Printf("seat %s: seat directory of epoch %d fetched: %d seats, %d bytes, sha256 %s in %s (%d attempt(s))",
			message.SeatID, message.Epoch, len(directory.Seats), len(fetched.Bytes), ref.SHA256, fetched.Duration, fetched.Attempts)
	} else {
		log.Printf("seat %s: seat directory of epoch %d reused: %d seats, sha256 %s", message.SeatID, message.Epoch, len(directory.Seats), ref.SHA256)
	}
	return directory, fetched.Bytes, nil
}

type workerRun struct {
	owner *SeatLanes
	run   string
	lanes *runstream.Lanes
	rules map[string]runcontrol.LaneRule

	collectives map[string]runcontrol.CollectiveRule
	laneKey     ed25519.PrivateKey
	engineID    string
	engine      ed25519.PublicKey

	ctx    context.Context
	cancel context.CancelFunc

	keysMu sync.RWMutex
	local  map[string]bool
	peers  map[string]ed25519.PublicKey
	hosts  map[string]string
	agents map[string]string

	mu    sync.Mutex
	seats map[string]*workerLaneSeat

	circuit   string
	accepting bool
	links     map[string]bool

	planning map[string]bool

	notes       map[string]bool
	streamNotes map[laneNote]bool

	lanePeers map[string][]runcontrol.SeatLanePeer
	tickets   map[string]laneTicket
	mount     *laneMount
}

type workerLaneSeat struct {
	attemptID string
	pending   []runseat.BookedReceipt
	breach    string
}

func (s *SeatLanes) AttachLanes(_ context.Context, attach runseat.LaneAttach) error {
	if err := attach.ValidateWorkspace(s.scratch); err != nil {
		return err
	}
	if err := attach.Streams.Validate(); err != nil {
		return err
	}
	run, err := s.runFor(attach.RunID, attach.Streams)
	if err != nil {
		return err
	}
	run.mu.Lock()
	previous := run.seats[attach.SeatID]
	run.mu.Unlock()
	if previous != nil {

		run.lanes.DetachSeat(attach.SeatID)
	}
	run.mu.Lock()
	if previous == nil || previous.attemptID != attach.AttemptID {
		run.seats[attach.SeatID] = &workerLaneSeat{attemptID: attach.AttemptID}
	}
	run.mu.Unlock()
	run.keysMu.Lock()
	run.local[attach.SeatID] = true
	run.keysMu.Unlock()
	if _, err := run.lanes.AttachSeat(attach.SeatID, attach.Workspace); err != nil {
		s.dropSeat(run, attach.SeatID)
		return err
	}
	return nil
}

func (s *SeatLanes) runFor(runID string, streams runseat.Streams) (*workerRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.runs[runID]; run != nil {
		return run, nil
	}
	seed, _ := hex.DecodeString(streams.LaneKey)
	engine, _ := base64.StdEncoding.DecodeString(streams.EngineKey.PublicKey)
	run := &workerRun{owner: s, run: runID, rules: streams.LaneRules(), collectives: streams.CollectiveRules(), laneKey: ed25519.NewKeyFromSeed(seed), engineID: streams.EngineKey.KeyID,
		engine: ed25519.PublicKey(engine), local: map[string]bool{}, peers: map[string]ed25519.PublicKey{}, hosts: map[string]string{},
		agents: map[string]string{}, seats: map[string]*workerLaneSeat{}, links: map[string]bool{}, planning: map[string]bool{}, lanePeers: map[string][]runcontrol.SeatLanePeer{},
		tickets: map[string]laneTicket{}, notes: map[string]bool{}, streamNotes: map[laneNote]bool{}}
	run.ctx, run.cancel = context.WithCancel(context.Background())
	specs := make([]runstream.LaneSpec, 0, len(streams.Lanes))
	for name, lane := range streams.Lanes {
		specs = append(specs, laneSpec(name, lane))
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })

	var lanes *runstream.Lanes
	var err error
	shared.Do(func() {
		lanes, err = runstream.NewLanes(runstream.LanesConfig{
			Host:  runstream.HostConfig{RunID: runID, HostID: s.nodeID, Keys: laneKeys{run: run}, Events: run.event},
			Lanes: specs, Collectives: streams.CollectiveSpecs(), InHostCarriers: laneInHostCarriers,
			HostOf: run.hostOf, ProtocolError: run.breach,
			Logf: func(format string, args ...any) {
				log.Printf("run %s lanes: "+format, append([]any{runID}, args...)...)
			},
		})
	})
	if err != nil {
		run.cancel()
		return nil, err
	}
	run.lanes = lanes
	s.runs[runID] = run
	return run, nil
}

func laneSpec(name string, lane runcontrol.StreamLane) runstream.LaneSpec {
	mode := runstream.ModeFrames
	if lane.Mode == "bytes" {
		mode = runstream.ModeBytes
	}
	spec := runstream.LaneSpec{
		LaneConfig: runstream.LaneConfig{Name: name, Mode: mode, FrameMaxBytes: lane.FrameMaxBytes, WindowFrames: lane.WindowFrames,
			Resume: time.Duration(lane.ResumeSeconds) * time.Second, ReceiptEveryFrames: lane.Receipts.EveryFrames,
			ReceiptEvery: time.Duration(lane.Receipts.EverySeconds) * time.Second, RateBytesPerSecond: lane.RateBytesPerSecond},
		From: lane.From, To: lane.To,
		Choose:  runstream.Chooser{Kind: lane.Choose.Kind, Sticky: lane.Choose.Sticky != nil && *lane.Choose.Sticky, Lane: lane.Choose.Lane},
		Audited: lane.Audit != nil,
	}
	if lane.Retain != nil {
		spec.Retain = &runstream.Retention{Frames: lane.Retain.Frames, MaxBytes: lane.Retain.MaxBytes,
			Seconds: time.Duration(lane.Retain.Seconds) * time.Second, ByKey: lane.Retain.ByKey}
	}
	return spec
}

type laneKeys struct{ run *workerRun }

func (k laneKeys) Sign(seat string, message []byte) ([]byte, error) {
	k.run.keysMu.RLock()
	local := k.run.local[seat]
	k.run.keysMu.RUnlock()
	if !local {
		return nil, fmt.Errorf("seat %s is not on this Worker", seat)
	}
	return ed25519.Sign(k.run.laneKey, message), nil
}

func (k laneKeys) SeatKey(seat string) (ed25519.PublicKey, bool) {
	k.run.keysMu.RLock()
	defer k.run.keysMu.RUnlock()
	if k.run.local[seat] {
		return k.run.laneKey.Public().(ed25519.PublicKey), true
	}
	key, found := k.run.peers[seat]
	return key, found
}

func (k laneKeys) EngineKey(keyID string) (ed25519.PublicKey, bool) {
	if keyID != k.run.engineID || len(k.run.engine) != ed25519.PublicKeySize {
		return nil, false
	}
	return k.run.engine, true
}

func (r *workerRun) event(event runstream.Event) {
	note := laneNote{kind: event.Kind, stream: event.StreamID}
	r.mu.Lock()
	if event.Kind == runstream.EventReceipt && event.Receipt != nil {
		seatID := event.ToSeat
		if event.Sender {
			seatID = event.FromSeat
		}
		if seat := r.seats[seatID]; seat != nil {
			seat.pending = append(seat.pending, runseat.BookedReceipt{Receipt: *event.Receipt, Out: event.Sender})
		}
	}
	first := !r.streamNotes[note]
	if first {
		r.streamNotes[note] = true
	}
	r.mu.Unlock()
	if first {
		r.logStream(event)
	}
}

func (r *workerRun) breach(seatID string, err error) {
	r.mu.Lock()
	if seat := r.seats[seatID]; seat != nil && seat.breach == "" {
		seat.breach = err.Error()
	}
	r.mu.Unlock()
}

func (s *SeatLanes) seat(runID, seatID, attemptID string) (*workerRun, error) {
	s.mu.Lock()
	run := s.runs[runID]
	s.mu.Unlock()
	if run == nil {
		return nil, fmt.Errorf("run %s has no lane seat on this Worker", runID)
	}
	run.mu.Lock()
	seat := run.seats[seatID]
	run.mu.Unlock()
	if seat == nil || seat.attemptID != attemptID {
		return nil, fmt.Errorf("seat %s of run %s is not a lane seat of this Worker for attempt %s", seatID, runID, attemptID)
	}
	return run, nil
}

func (s *SeatLanes) ApplyLanes(ctx context.Context, request runseat.LaneStreams) error {
	run, err := s.seat(request.RunID, request.SeatID, request.AttemptID)
	if err != nil {
		return err
	}
	message := request.Streams
	if message.RunID != request.RunID || message.SeatID != request.SeatID {
		return errors.New("the seat_streams is another seat's")
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if _, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded); err != nil {
		return err
	}
	peers := make(map[string]ed25519.PublicKey, len(request.Peers))
	for seat, peer := range request.Peers {
		key, err := base64.StdEncoding.DecodeString(peer.LaneKey)
		if err != nil || len(key) != ed25519.PublicKeySize || peer.NodeID == "" {
			return fmt.Errorf("the Worker host of seat %s", seat)
		}
		peers[seat] = key
	}

	agentKeys := make(map[string]ed25519.PublicKey, len(message.LanePeers))
	for _, peer := range message.LanePeers {
		key, err := base64.StdEncoding.DecodeString(peer.PublicKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return fmt.Errorf("the receipt key of agent seat %s", peer.SeatID)
		}
		agentKeys[peer.SeatID] = key
	}
	directory, document, err := s.directories.fetch(ctx, message)
	if err != nil {
		return err
	}
	pairDirectory := directory.LaneDirectory()
	names := make([]string, 0, len(run.rules))
	for name := range run.rules {
		names = append(names, name)
	}
	sort.Strings(names)
	var pairs []runstream.LanePair
	allowed := map[runstream.LanePair]bool{}
	for _, name := range names {
		for _, pair := range runcontrol.LanePairs(pairDirectory, run.rules, name) {
			lanePair := runstream.LanePair{Lane: name, From: pair.From, To: pair.To}
			pairs = append(pairs, lanePair)
			allowed[lanePair] = true
		}
	}

	names = names[:0]
	for name := range run.collectives {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, pair := range runcontrol.CollectivePairs(pairDirectory, run.collectives, name) {
			lanePair := runstream.LanePair{Lane: name, From: pair.From, To: pair.To}
			pairs = append(pairs, lanePair)
			allowed[lanePair] = true
		}
	}
	keys := laneKeys{run: run}
	grants := make([]runstream.PairGrant, 0, len(message.Grants))
	for _, grant := range message.Grants {
		converted := runstream.PairGrant{Type: grant.Type, RunID: grant.RunID, Epoch: uint64(grant.Epoch), Lane: grant.Lane,
			FromSeat: grant.FromSeat, ToSeat: grant.ToSeat, Carrier: grant.Carrier, NotAfter: grant.NotAfter,
			EngineKeyID: grant.EngineKeyID, Signature: grant.Signature}
		key, found := keys.EngineKey(grant.EngineKeyID)
		switch {
		case !found || !runstream.VerifyGrant(converted, key):
			return fmt.Errorf("the grant of %s %s→%s is not the run's engine's", grant.Lane, grant.FromSeat, grant.ToSeat)
		case !allowed[runstream.LanePair{Lane: grant.Lane, From: grant.FromSeat, To: grant.ToSeat}]:
			return fmt.Errorf("the grant of %s %s→%s names no pair of the directory", grant.Lane, grant.FromSeat, grant.ToSeat)
		}
		grants = append(grants, converted)
	}
	seats := make([]runstream.DirectorySeat, len(directory.Seats))
	for index, seat := range directory.Seats {
		entry := runstream.DirectorySeat{SeatID: seat.SeatID, Role: seat.Role, Groups: seat.Groups}
		if entry.Groups == nil {
			entry.Groups = map[string]string{}
		}
		if seat.Shard != nil {
			shard := int(*seat.Shard)
			entry.Shard = &shard
		}
		if seat.Range != nil {
			entry.Range = &[2]int{int(seat.Range[0]), int(seat.Range[1])}
		}
		seats[index] = entry
	}
	run.keysMu.Lock()
	for seat, key := range peers {
		if !run.local[seat] {
			run.peers[seat] = key
			run.hosts[seat] = request.Peers[seat].NodeID
		}
	}
	for _, peer := range message.LanePeers {
		run.peers[peer.SeatID] = agentKeys[peer.SeatID]
		run.agents[peer.SeatID] = peer.Host
	}
	run.keysMu.Unlock()
	if err := run.lanes.Apply(request.SeatID, runstream.Directory{Epoch: uint64(message.Epoch), Seats: seats, Pairs: pairs, Document: document}, grants); err != nil {
		return err
	}
	run.logApplied(request.SeatID, uint64(message.Epoch), message.Grants, request.Circuit)
	run.setLanePeers(request.SeatID, message.LanePeers)
	if request.Circuit != "" {
		run.linkPeers(request.Circuit, message.Grants)
	}
	return nil
}

func (s *SeatLanes) LaneState(_ context.Context, request runseat.LaneSeat) (runseat.LaneState, error) {
	run, err := s.seat(request.RunID, request.SeatID, request.AttemptID)
	if err != nil {
		return runseat.LaneState{}, err
	}
	if request.Flush {

		run.lanes.Flush(request.SeatID)
		settle, cancel := context.WithTimeout(run.ctx, laneSettleTimeout)
		if err := run.lanes.Settle(settle, request.SeatID); err != nil {
			log.Printf("run %s lanes: %v; the later receipts are reported with a later round", run.run, err)
		}
		cancel()
	}
	return run.take(request.SeatID, func(booked runseat.BookedReceipt) bool {
		return request.Flush || (request.ThroughPeriod > 0 && booked.Receipt.Period <= request.ThroughPeriod)
	}), nil
}

func (r *workerRun) take(seatID string, taken func(runseat.BookedReceipt) bool) runseat.LaneState {
	r.mu.Lock()
	defer r.mu.Unlock()
	seat := r.seats[seatID]
	if seat == nil {
		return runseat.LaneState{Receipts: []runseat.BookedReceipt{}}
	}
	state := runseat.LaneState{Receipts: []runseat.BookedReceipt{}, Breach: seat.breach}
	kept := seat.pending[:0]
	for _, booked := range seat.pending {
		if taken(booked) {
			state.Receipts = append(state.Receipts, booked)
		} else {
			kept = append(kept, booked)
		}
	}
	seat.pending = kept
	return state
}

func (s *SeatLanes) DetachLanes(_ context.Context, request runseat.LaneSeat) (runseat.LaneState, error) {
	run, err := s.seat(request.RunID, request.SeatID, request.AttemptID)
	if err != nil {
		return runseat.LaneState{}, err
	}

	run.lanes.DetachSeat(request.SeatID)
	state := run.take(request.SeatID, func(runseat.BookedReceipt) bool { return true })
	s.dropSeat(run, request.SeatID)
	return state, nil
}

func (s *SeatLanes) ExportState(ctx context.Context, handoff runseat.LaneHandoff) (string, error) {
	run, err := s.seat(handoff.RunID, handoff.SeatID, handoff.AttemptID)
	if err != nil {
		return "", err
	}
	return run.lanes.RequestExport(ctx, handoff.SeatID, handoff.RequestID, handoff.ForSeat)
}

func (s *SeatLanes) ImportState(ctx context.Context, handoff runseat.LaneHandoff) error {
	run, err := s.seat(handoff.RunID, handoff.SeatID, handoff.AttemptID)
	if err != nil {
		return err
	}
	return run.lanes.RequestImport(ctx, handoff.SeatID, handoff.RequestID, handoff.Path)
}

func (s *SeatLanes) ExportAudit(_ context.Context, audit runseat.LaneAudit) (runseat.LaneAuditExported, error) {
	run, err := s.seat(audit.RunID, audit.SeatID, audit.AttemptID)
	if err != nil {
		return runseat.LaneAuditExported{}, err
	}
	if !host.RPCIDPattern.MatchString(audit.MessageID) || len(audit.Positions) == 0 || len(audit.Positions) > runstream.MaxAuditFrames {
		return runseat.LaneAuditExported{}, errors.New("an audit names its message and 1 to 64 positions")
	}
	data, err := base64.StdEncoding.DecodeString(audit.Batch)
	if err != nil || len(data) > runseat.MaxHeldBatchBytes {
		return runseat.LaneAuditExported{}, errors.New("the receipt batch is not base64 within its bound")
	}
	batch, issues := runstream.ValidateReceiptBatch(data)
	if len(issues) > 0 {
		return runseat.LaneAuditExported{}, fmt.Errorf("the receipt batch: %w", issues)
	}
	positions := make([]uint64, len(audit.Positions))
	for at, position := range audit.Positions {
		if position < 0 {
			return runseat.LaneAuditExported{}, errors.New("a position is not negative")
		}
		positions[at] = uint64(position)
	}
	path := runseat.LaneAuditPath(audit.MessageID)
	file := filepath.Join(runseat.WorkspaceDirectory(s.scratch, audit.AttemptID), filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return runseat.LaneAuditExported{}, err
	}
	output, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return runseat.LaneAuditExported{}, err
	}
	writer := bufio.NewWriterSize(output, 1<<20)
	frames, err := run.lanes.ExportAudit(runstream.AuditExportRequest{SeatID: audit.SeatID, Lane: audit.Lane, To: audit.To,
		Receipts: uint64(audit.Receipts), Batch: *batch, Positions: positions}, writer)
	if err = errors.Join(err, writer.Flush(), output.Close()); err != nil || len(frames) == 0 {
		_ = os.Remove(file)
		return runseat.LaneAuditExported{Frames: []runcontrol.AuditFrame{}}, err
	}
	exported := runseat.LaneAuditExported{Path: path, Frames: make([]runcontrol.AuditFrame, len(frames))}
	for at, frame := range frames {
		exported.Frames[at] = runcontrol.AuditFrame{Position: int64(frame.Position), StreamID: frame.StreamID, Seq: int64(frame.Seq)}
	}
	return exported, nil
}

func (s *SeatLanes) dropSeat(run *workerRun, seatID string) {
	run.mu.Lock()
	delete(run.seats, seatID)
	last := len(run.seats) == 0
	run.mu.Unlock()
	run.setLanePeers(seatID, nil)
	run.keysMu.Lock()
	delete(run.local, seatID)
	run.keysMu.Unlock()
	if !last {
		return
	}
	s.mu.Lock()
	if s.runs[run.run] == run {
		delete(s.runs, run.run)
	}
	s.mu.Unlock()
	run.cancel()
	run.unmount()
	run.lanes.Close()
}
