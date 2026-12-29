package runstream

import (
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

type Lanes struct {
	host   *Host
	config LanesConfig
	lanes  map[string]*LaneSpec

	collectives map[string]*collectiveLane

	laneIndex map[string]uint8
	laneNames []string

	events func(Event)

	mu        sync.Mutex
	directory *Directory

	peers map[string]map[string][]string

	rings map[string]map[string]string
	order map[string]int
	seats map[string]*DirectorySeat
	lost  map[string]bool
	local map[string]*localSeat
	pairs map[pairKey]*inPair

	outs    map[pairKey]*OutStream
	ins     map[[16]byte]*remoteIn
	replays map[pairKey][]*keptFrame
	serving map[*Session]bool

	collectiveIns map[pairKey]*remoteIn

	waitingIns map[[16]byte]waitingIn

	collectiveCond *sync.Cond

	connections uint64

	bytesConns map[bytesConnKey]*bytesConn
	bytesEnded map[bytesConnKey]bool
	closed     bool
	done       chan struct{}
}

type LaneSpec struct {
	LaneConfig

	From, To string
	Choose   Chooser

	Retain *Retention

	Audited bool

	collective bool
}

type Retention struct {
	Frames   int
	MaxBytes uint64
	Seconds  time.Duration
	ByKey    bool
}

type DirectorySeat struct {
	SeatID string
	Role   string
	Shard  *int
	Range  *[2]int
	Groups map[string]string
}

type LanePair struct {
	Lane, From, To string
}

type Directory struct {
	Epoch    uint64
	Seats    []DirectorySeat
	Pairs    []LanePair
	Scores   map[string]float64
	Document []byte
}

type LanesConfig struct {
	Host  HostConfig
	Lanes []LaneSpec

	Collectives []CollectiveSpec

	ProtocolError func(seat string, err error)

	SocketOwner func(seat, path string) error

	HostOf func(seat string) (string, bool)

	InHostCarriers []string
	Logf           func(format string, args ...any)
}

const DirectoryFolder = "directory"

type pairKey struct {
	lane, from, to string
}

var ErrSocketBreach = errors.New("runstream: seat socket breach")

func NewLanes(config LanesConfig) (*Lanes, error) {
	if config.Logf == nil {
		config.Logf = func(string, ...any) {}
	}
	if config.ProtocolError == nil {
		config.ProtocolError = func(string, error) {}
	}
	if len(config.InHostCarriers) == 0 {
		config.InHostCarriers = []string{CarrierInHost}
	}
	for _, carrier := range config.InHostCarriers {
		if !slices.Contains(Carriers, carrier) {
			return nil, fmt.Errorf("runstream: in-host carrier %q", carrier)
		}
	}
	config.Host.Lanes = config.Host.Lanes[:0:0]
	names := make([]string, 0, len(config.Lanes))
	lanes := map[string]*LaneSpec{}
	for index := range config.Lanes {
		spec := config.Lanes[index]
		if err := spec.LaneConfig.normalize(); err != nil {
			return nil, err
		}
		if !slices.Contains(Choosers, spec.Choose.Kind) {
			return nil, fmt.Errorf("runstream: lane %s: chooser %q", spec.Name, spec.Choose.Kind)
		}
		if spec.Retain != nil && (spec.Retain.Frames < 1 || spec.Retain.MaxBytes < 1 || spec.Retain.Seconds <= 0) {
			return nil, fmt.Errorf("runstream: lane %s: retention bounds", spec.Name)
		}
		if spec.Audited && spec.Retain == nil {
			return nil, fmt.Errorf("runstream: lane %s: an audited lane retains its frames", spec.Name)
		}
		if _, found := lanes[spec.Name]; found {
			return nil, fmt.Errorf("runstream: lane %s twice", spec.Name)
		}
		lanes[spec.Name] = &spec
		names = append(names, spec.Name)
		config.Host.Lanes = append(config.Host.Lanes, spec.LaneConfig)
	}
	for _, spec := range lanes {
		if spec.Choose.Kind == ChooseFollow || spec.Choose.Kind == ChoosePath {
			if _, found := lanes[spec.Choose.Lane]; !found {
				return nil, fmt.Errorf("runstream: lane %s: %s lane %q is not declared", spec.Name, spec.Choose.Kind, spec.Choose.Lane)
			}
		}
	}
	if len(config.Collectives) > MaxCollectives {
		return nil, fmt.Errorf("runstream: at most %d lane collectives", MaxCollectives)
	}
	collectives := map[string]*collectiveLane{}
	for _, spec := range config.Collectives {
		collective, err := newCollectiveLane(spec)
		if err != nil {
			return nil, err
		}
		if lanes[spec.Name] != nil || collectives[spec.Name] != nil {
			return nil, fmt.Errorf("runstream: collective %s: the name of a lane or another collective", spec.Name)
		}
		collectives[spec.Name] = collective
		config.Host.Lanes = append(config.Host.Lanes, collective.lane.LaneConfig)
	}
	sort.Strings(names)
	index := map[string]uint8{}
	for position, name := range names {
		index[name] = uint8(position)
	}
	events := config.Host.Events
	if events == nil {
		events = func(Event) {}
	}
	l := &Lanes{config: config, lanes: lanes, collectives: collectives, laneIndex: index, laneNames: names, events: events, peers: map[string]map[string][]string{},
		rings: map[string]map[string]string{}, order: map[string]int{}, seats: map[string]*DirectorySeat{},
		lost: map[string]bool{}, local: map[string]*localSeat{}, pairs: map[pairKey]*inPair{}, outs: map[pairKey]*OutStream{}, ins: map[[16]byte]*remoteIn{},
		replays: map[pairKey][]*keptFrame{}, serving: map[*Session]bool{}, collectiveIns: map[pairKey]*remoteIn{},
		waitingIns: map[[16]byte]waitingIn{}, done: make(chan struct{}),
		bytesConns: map[bytesConnKey]*bytesConn{}, bytesEnded: map[bytesConnKey]bool{}}
	l.collectiveCond = sync.NewCond(&l.mu)
	hostConfig := config.Host
	hostConfig.Events = l.sessionEvent
	host, err := NewHost(hostConfig)
	if err != nil {
		return nil, err
	}
	l.host = host
	go l.tickLoop()
	return l, nil
}

func (l *Lanes) Host() *Host { return l.host }

func (l *Lanes) Epoch() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.directory == nil {
		return 0
	}
	return l.directory.Epoch
}

func (l *Lanes) Close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	close(l.done)
	for _, pair := range l.pairs {
		l.closePairLocked(pair, CloseRunTerminal)
	}
	l.closeBytesLocked(func(*bytesConn) bool { return true })
	seats := make([]*localSeat, 0, len(l.local))
	for _, seat := range l.local {
		seat.stopCollectivesLocked()
		seats = append(seats, seat)
	}
	waiting := make([]*InStream, 0, len(l.waitingIns))
	for id, entry := range l.waitingIns {
		waiting = append(waiting, entry.in)
		delete(l.waitingIns, id)
	}
	l.mu.Unlock()
	for _, in := range waiting {
		in.End(CloseRunTerminal)
	}
	for _, seat := range seats {
		seat.stop()
	}
	l.host.Close()
}

func (l *Lanes) Apply(seatID string, directory Directory, grants []PairGrant) error {
	l.mu.Lock()
	err := l.applyLocked(seatID, directory, grants)
	ending := l.takeWaitingInsLocked()
	l.mu.Unlock()
	for _, end := range ending {
		end.in.End(end.reason)
	}
	return err
}

func (l *Lanes) applyLocked(seatID string, directory Directory, grants []PairGrant) error {
	seat := l.local[seatID]
	if seat == nil {
		return fmt.Errorf("%w: %s", ErrNotLocalSeat, seatID)
	}
	if seat.laneless {
		return fmt.Errorf("runstream: seat %s is an auditor in no lane: it takes no directory", seatID)
	}
	current := uint64(0)
	if l.directory != nil {
		current = l.directory.Epoch
	}
	switch {
	case directory.Epoch < current:
		return fmt.Errorf("runstream: the directory of epoch %d is older than %d", directory.Epoch, current)
	case directory.Epoch > current:
		var err error
		if directory.Epoch > l.host.Epoch() {
			err = l.host.AdvanceEpoch(directory.Epoch, grants...)
		} else {
			err = l.host.AddGrants(grants...)
		}
		l.setDirectoryLocked(directory)
		if err != nil {
			l.config.Logf("runstream: seat %s: %v", seatID, err)
		}
	default:
		if err := l.host.AddGrants(grants...); err != nil {
			l.config.Logf("runstream: seat %s: %v", seatID, err)
		}
		l.readyLocked()
		l.wakeCollectivesLocked()
	}
	return l.stageLocked(seat)
}

func (l *Lanes) setDirectoryLocked(directory Directory) {
	previous := l.seats
	previousEpoch := uint64(0)
	if l.directory != nil {
		previousEpoch = l.directory.Epoch
	}
	copied := directory
	l.directory = &copied
	l.seats = map[string]*DirectorySeat{}
	for index := range copied.Seats {
		seat := &copied.Seats[index]
		l.seats[seat.SeatID] = seat
	}
	l.order = map[string]int{}
	for index, seat := range copied.Seats {
		l.order[seat.SeatID] = index
	}
	l.peers = map[string]map[string][]string{}
	l.rings = map[string]map[string]string{}
	for _, pair := range copied.Pairs {
		if l.collectives[pair.Lane] != nil {
			ring := l.rings[pair.Lane]
			if ring == nil {
				ring = map[string]string{}
				l.rings[pair.Lane] = ring
			}
			ring[pair.From] = pair.To
			continue
		}
		if l.lanes[pair.Lane] == nil {
			continue
		}
		bySender := l.peers[pair.Lane]
		if bySender == nil {
			bySender = map[string][]string{}
			l.peers[pair.Lane] = bySender
		}
		bySender[pair.From] = append(bySender[pair.From], pair.To)
	}
	for seat := range l.lost {
		if l.seats[seat] == nil {
			delete(l.lost, seat)
		}
	}
	for key, pair := range l.pairs {
		live := l.inPairSetLocked(key.lane, key.from, key.to)
		if pair.lane.collective {
			live = l.rings[key.lane][key.from] == key.to && !l.lost[key.from] && !l.lost[key.to]
		}
		if !live && !pair.reverse {
			l.closePairLocked(pair, CloseEpochFenced)
		}
	}

	for _, seat := range l.local {
		if err := l.stageLocked(seat); err != nil {
			l.config.Logf("%v", err)
		}
	}
	if previousEpoch > 0 {
		l.membershipLocked(previous, copied.Epoch)
		l.moveRoutesLocked(RouteMovedDirectoryChanged)
	}
	l.readyLocked()
	l.fenceCollectivesLocked()
}

func (l *Lanes) membershipLocked(previous map[string]*DirectorySeat, epoch uint64) {
	var events []any
	for _, seat := range sortedSeats(previous) {
		if l.seats[seat.SeatID] == nil {
			events = append(events, membership(SocketSeatLostType, seat, epoch))
		}
	}
	for index := range l.directory.Seats {
		seat := &l.directory.Seats[index]
		if previous[seat.SeatID] == nil {
			events = append(events, membership(SocketSeatJoinedType, seat, epoch))
		}
	}
	for _, local := range l.local {
		if local.laneless {
			continue
		}
		for _, event := range events {
			local.sendLocked(event, nil, -1)
		}
	}
}

func sortedSeats(seats map[string]*DirectorySeat) []*DirectorySeat {
	list := make([]*DirectorySeat, 0, len(seats))
	for _, seat := range seats {
		list = append(list, seat)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SeatID < list[j].SeatID })
	return list
}

func membership(kind string, seat *DirectorySeat, epoch uint64) *SocketMembership {
	groups := seat.Groups
	if groups == nil {
		groups = map[string]string{}
	}
	return &SocketMembership{Type: kind, Seat: seat.SeatID, Role: seat.Role, Shard: seat.Shard, Range: seat.Range, Groups: groups, Epoch: epoch}
}

func (l *Lanes) MarkLost(seatID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	seat := l.seats[seatID]
	if seat == nil || l.lost[seatID] {
		return
	}
	l.lost[seatID] = true
	for key, pair := range l.pairs {
		if key.from == seatID || key.to == seatID {
			l.closePairLocked(pair, CloseSeatLost)
		}
	}
	l.endRemoteLocked(func(key pairKey) bool { return key.from == seatID || key.to == seatID }, CloseSeatLost)
	event := membership(SocketSeatLostType, seat, l.directory.Epoch)
	for id, local := range l.local {
		if id != seatID && !local.laneless {
			local.sendLocked(event, nil, -1)
		}
	}
	l.moveRoutesLocked(RouteMovedPeerLost)
	l.loseCollectivesLocked(seatID)
}

func (l *Lanes) stageLocked(seat *localSeat) error {
	if seat.laneless || l.directory == nil || seat.stagedEpoch >= l.directory.Epoch {
		return nil
	}
	name := path.Join(DirectoryFolder, strconv.FormatUint(l.directory.Epoch, 10)+".json")
	if err := writeWorkspaceFile(seat.workspace, name, l.directory.Document); err != nil {
		return fmt.Errorf("runstream: stage the directory for %s: %w", seat.id, err)
	}
	seat.stagedEpoch = l.directory.Epoch
	seat.stagedPath = name
	seat.sendLocked(&SocketDirectory{Type: SocketDirectoryType, Epoch: l.directory.Epoch, Path: name}, nil, -1)
	return nil
}

func writeWorkspaceFile(workspace, name string, data []byte) error {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	temporary := name + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		_ = root.Remove(temporary)
		return err
	}
	if err := file.Close(); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	if err := root.Rename(temporary, name); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	return nil
}

func (l *Lanes) inPairSetLocked(lane, from, to string) bool {
	return slices.Contains(l.peers[lane][from], to) && !l.lost[from] && !l.lost[to]
}

func (l *Lanes) candidatesLocked(lane *LaneSpec, sender string) []Candidate {
	var candidates []Candidate
	for _, to := range l.peers[lane.Name][sender] {
		if l.lost[to] {
			continue
		}
		candidate := Candidate{Seat: to, Weight: l.directory.Scores[to]}
		if lane.Choose.Kind == ChooseLeastLoaded && lane.Mode == ModeFrames {
			candidate.Free = l.freeLocked(lane, sender, to)
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

func (l *Lanes) freeLocked(lane *LaneSpec, from, to string) uint64 {
	if l.local[to] != nil {
		if pair := l.openPairLocked(lane, from, to); pair != nil {
			return pair.freeFrames()
		}
		return 0
	}
	if out := l.outLocked(lane, from, to); out != nil {
		return out.Free()
	}
	return 0
}

func (l *Lanes) routeLocked(seat *localSeat, lane *LaneSpec, key uint64) string {
	if l.directory == nil || l.lost[seat.id] {
		return ""
	}
	candidates := l.candidatesLocked(lane, seat.id)
	isCandidate := func(peer string) bool {
		for _, candidate := range candidates {
			if candidate.Seat == peer {
				return true
			}
		}
		return false
	}
	routes := seat.routes(lane.Name)
	if bound, found := routes.bound.get(key); found && isCandidate(bound) {
		return bound
	}
	switch lane.Choose.Kind {
	case ChooseProgram:
		return ""
	case ChooseFollow:
		other := seat.routes(lane.Choose.Lane)
		if peer, found := other.bound.get(key); found && isCandidate(peer) {
			return peer
		}
		if peer, found := other.last.get(key); found && isCandidate(peer) {
			return peer
		}
		if spec := l.lanes[lane.Choose.Lane]; spec != nil && spec.Choose.Kind != ChooseFollow {
			if peer := l.routeLocked(seat, spec, key); isCandidate(peer) {
				return peer
			}
		}
		return ""
	case ChoosePath:
		if peer, found := seat.routes(lane.Choose.Lane).from.get(key); found && isCandidate(peer) {
			return peer
		}
		return ""
	}
	return Pick(lane.Choose.Kind, lane.Name, key, candidates)
}

func (l *Lanes) moveRoutesLocked(reason string) {
	for _, seat := range l.local {
		for _, name := range sortedLaneNames(seat.lanes) {
			lane := l.lanes[name]
			routes := seat.lanes[name]
			if lane == nil {
				continue
			}
			moved := map[uint64]bool{}
			for _, key := range routes.bound.keys() {
				from, _ := routes.bound.get(key)
				if l.inPairSetLocked(name, seat.id, from) {
					continue
				}
				routes.bound.remove(key)
				to := l.routeLocked(seat, lane, key)
				if to != "" && (lane.Choose.Sticky || lane.Choose.Kind == ChooseProgram) {
					routes.bound.set(key, to)
				}
				seat.routeMovedLocked(name, key, from, to, l.moveReasonLocked(from, reason))
				moved[key] = true
			}
			for _, key := range routes.last.keys() {
				if moved[key] {
					continue
				}
				from, _ := routes.last.get(key)
				gone := !l.inPairSetLocked(name, seat.id, from)
				stateless := !lane.Choose.Sticky && (lane.Choose.Kind == ChooseFixed || lane.Choose.Kind == ChooseHash || lane.Choose.Kind == ChooseWeighted)
				if !gone && !stateless {
					continue
				}
				if _, bound := routes.bound.get(key); bound && !gone {
					continue
				}
				to := l.routeLocked(seat, lane, key)
				if to == from {
					continue
				}
				if to == "" {
					routes.last.remove(key)
				} else {
					routes.last.set(key, to)
				}
				seat.routeMovedLocked(name, key, from, to, l.moveReasonLocked(from, reason))
			}
		}
	}
}

func (l *Lanes) moveReasonLocked(from, reason string) string {
	if l.lost[from] {
		return RouteMovedPeerLost
	}
	return reason
}

func sortedLaneNames(lanes map[string]*laneRoutes) []string {
	names := make([]string, 0, len(lanes))
	for name := range lanes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (l *Lanes) readyLocked() {
	for _, seat := range l.local {
		for lane := range seat.waitingLane {
			spec := l.lanes[lane]
			if l.directory != nil && spec != nil && len(l.candidatesLocked(spec, seat.id)) > 0 {
				delete(seat.waitingLane, lane)
				seat.sendLocked(&SocketReady{Type: SocketReadyType, Lane: lane}, nil, -1)
			}
		}
		for key := range seat.waitingPeer {
			spec := l.lanes[key.lane]
			if spec == nil || l.directory == nil || !l.inPairSetLocked(key.lane, seat.id, key.to) {
				continue
			}
			if spec.Mode == ModeBytes && (l.local[key.to] == nil || l.local[key.to].conn == nil) {
				continue
			}
			if l.canSendLocked(spec, seat.id, key.to, 0) {
				delete(seat.waitingPeer, key)
				to := key.to
				seat.sendLocked(&SocketReady{Type: SocketReadyType, Lane: key.lane, To: &to}, nil, -1)
			}
		}
	}
}

func (l *Lanes) canSendLocked(lane *LaneSpec, from, to string, size int) bool {
	if l.local[to] == nil {
		return l.canSendRemoteLocked(lane, from, to, size)
	}
	pair := l.openPairLocked(lane, from, to)
	return pair != nil && pair.canSend(size)
}

func (l *Lanes) Flush(seatID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.host.config.Now()
	for key, pair := range l.pairs {
		if key.from == seatID || key.to == seatID {
			pair.receiptLocked(now)
		}
	}
	for key, out := range l.outs {
		if key.from == seatID {
			out.Flush()
		}
	}
}

func (l *Lanes) tickLoop() {
	ticker := time.NewTicker(l.host.config.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			l.tick()
		case <-l.done:
			return
		}
	}
}

func (l *Lanes) tick() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.host.config.Now()
	for _, pair := range l.pairs {
		if now.Sub(pair.lastReceiptAt) >= pair.lane.ReceiptEvery {
			pair.receiptLocked(now)
		}
	}
	for _, seat := range l.local {
		for _, retained := range seat.retained {
			retained.expire(now)
		}
	}
}

func (l *Lanes) emit(event Event) {
	l.events(event)
}
