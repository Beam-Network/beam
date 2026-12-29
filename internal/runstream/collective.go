package runstream

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"time"
)

const (
	CollectiveBroadcast = "broadcast"
	CollectiveGather    = "gather"
	CollectiveAllgather = "allgather"
	CollectiveAllreduce = "allreduce"
)

var CollectiveOps = []string{CollectiveBroadcast, CollectiveGather, CollectiveAllgather, CollectiveAllreduce}

const (
	MaxCollectives = 16

	CollectiveMaxSeats = 64

	CollectiveMaxBytes = 8 << 30

	CollectiveFrameBytes = 1 << 20

	CollectiveWindowFrames = 16

	CollectiveResume = 10 * time.Second

	CollectiveReceiptFrames = 256
	CollectiveReceiptEvery  = 30 * time.Second

	CollectiveAlign = 64
)

const CollectiveFolder = "collective"

const CollectiveRingDomain = "beam.lane-collective-ring/v1"

type CollectiveSpec struct {
	Name string

	Group    string
	Op       string
	MaxBytes uint64
}

type collectiveLane struct {
	CollectiveSpec
	lane *LaneSpec
}

func newCollectiveLane(spec CollectiveSpec) (*collectiveLane, error) {
	if !laneName.MatchString(spec.Name) || !laneName.MatchString(spec.Group) {
		return nil, fmt.Errorf("runstream: collective %q on group %q", spec.Name, spec.Group)
	}
	if !slices.Contains(CollectiveOps, spec.Op) {
		return nil, fmt.Errorf("runstream: collective %s: op %q", spec.Name, spec.Op)
	}
	if spec.MaxBytes < 1 || spec.MaxBytes > CollectiveMaxBytes {
		return nil, fmt.Errorf("runstream: collective %s: max_bytes 1..%d", spec.Name, uint64(CollectiveMaxBytes))
	}
	lane := &LaneSpec{LaneConfig: LaneConfig{Name: spec.Name, Mode: ModeFrames, FrameMaxBytes: CollectiveFrameBytes, WindowFrames: CollectiveWindowFrames,
		Resume: CollectiveResume, ReceiptEveryFrames: CollectiveReceiptFrames, ReceiptEvery: CollectiveReceiptEvery}, collective: true}
	if err := lane.LaneConfig.normalize(); err != nil {
		return nil, err
	}
	return &collectiveLane{CollectiveSpec: spec, lane: lane}, nil
}

const (
	collectiveBegin byte = 1
	collectiveData  byte = 2
	collectiveAbort byte = 3
)

var abortReasons = []string{"", CollectiveFailedPeerLost, CollectiveFailedEpochFenced, CollectiveFailedMismatch}

type collectiveFrame struct {
	kind    byte
	tag     string
	epoch   uint64
	ring    [8]byte
	size    uint64
	step    uint16
	block   uint16
	offset  uint64
	reason  string
	payload []byte
}

func (f *collectiveFrame) descriptor() []byte {
	encoded := append(make([]byte, 0, 2+len(f.tag)+24), f.kind, byte(len(f.tag)))
	encoded = append(encoded, f.tag...)
	switch f.kind {
	case collectiveBegin:
		encoded = binary.BigEndian.AppendUint64(encoded, f.epoch)
		encoded = append(encoded, f.ring[:]...)
		encoded = binary.BigEndian.AppendUint64(encoded, f.size)
	case collectiveData:
		encoded = binary.BigEndian.AppendUint16(encoded, f.step)
		encoded = binary.BigEndian.AppendUint16(encoded, f.block)
		encoded = binary.BigEndian.AppendUint64(encoded, f.offset)
	case collectiveAbort:
		encoded = binary.BigEndian.AppendUint64(encoded, f.epoch)
		encoded = append(encoded, f.ring[:]...)
		encoded = append(encoded, byte(slices.Index(abortReasons, f.reason)))
	}
	return encoded
}

var errCollectiveFrame = errors.New("runstream: not a collective frame")

func decodeCollectiveFrame(commit, payload []byte) (*collectiveFrame, error) {
	if len(commit) < 2 || len(commit) < 2+int(commit[1]) {
		return nil, errCollectiveFrame
	}
	f := &collectiveFrame{kind: commit[0], tag: string(commit[2 : 2+commit[1]]), payload: payload}
	if !tagPattern.MatchString(f.tag) {
		return nil, errCollectiveFrame
	}
	rest := commit[2+commit[1]:]
	switch f.kind {
	case collectiveBegin:
		if len(rest) != 24 || len(payload) > 0 {
			return nil, errCollectiveFrame
		}
		f.epoch = binary.BigEndian.Uint64(rest)
		copy(f.ring[:], rest[8:16])
		f.size = binary.BigEndian.Uint64(rest[16:])
	case collectiveData:
		if len(rest) != 12 || len(payload) == 0 {
			return nil, errCollectiveFrame
		}
		f.step = binary.BigEndian.Uint16(rest)
		f.block = binary.BigEndian.Uint16(rest[2:])
		f.offset = binary.BigEndian.Uint64(rest[4:])
	case collectiveAbort:
		if len(rest) != 17 || rest[16] == 0 || int(rest[16]) >= len(abortReasons) || len(payload) > 0 {
			return nil, errCollectiveFrame
		}
		f.epoch = binary.BigEndian.Uint64(rest)
		copy(f.ring[:], rest[8:16])
		f.reason = abortReasons[rest[16]]
	default:
		return nil, errCollectiveFrame
	}
	if f.kind != collectiveData && (f.epoch < 1 || f.epoch > MaxSeq) || f.size > CollectiveMaxBytes || f.offset > MaxSeq {
		return nil, errCollectiveFrame
	}
	return f, nil
}

func ringDigest(members []string) [8]byte {
	hash := sha256.New()
	hash.Write([]byte(CollectiveRingDomain + "\n"))
	for _, member := range members {
		hash.Write([]byte(member + "\n"))
	}
	var digest [8]byte
	copy(digest[:], hash.Sum(nil))
	return digest
}

const (
	fromInput = iota
	fromPartial
	fromRecv
)

type sendPiece struct {
	step, block int
	length      int64
	from        int

	index  int
	offset int64
}

type recvPiece struct {
	step, block int
	length      int64
	staging     string
	offset      int64
	combine     bool
}

type localCopy struct {
	partial  int
	from, to int64
	length   int64
}

type callPlan struct {
	sends  []sendPiece
	recvs  []recvPiece
	copies []localCopy

	result      int64
	inputResult bool
}

func segment(size int64, p, k int) (int64, int64) {
	width := (size + int64(p) - 1) / int64(p)
	width = (width + CollectiveAlign - 1) / CollectiveAlign * CollectiveAlign
	return min(int64(k)*width, size), min(int64(k+1)*width, size)
}

func planCall(op string, p, r int, size int64) callPlan {
	mod := func(value int) int { return ((value % p) + p) % p }
	var plan callPlan
	switch op {
	case CollectiveBroadcast:
		plan.result = size
		if r == 0 {
			plan.inputResult = true
			if p > 1 {
				plan.sends = []sendPiece{{step: 0, block: 0, length: size, from: fromInput}}
			}
			return plan
		}
		plan.recvs = []recvPiece{{step: 0, block: 0, length: size}}
		if r < p-1 {
			plan.sends = []sendPiece{{step: 0, block: 0, length: size, from: fromRecv, index: 0}}
		}
	case CollectiveGather:
		if r == 0 {
			plan.result = int64(p) * size
			plan.copies = []localCopy{{partial: -1, length: size}}
			for index := range p - 1 {
				block := p - 1 - index
				plan.recvs = append(plan.recvs, recvPiece{step: index, block: block, length: size, offset: int64(block) * size})
			}
			return plan
		}

		plan.sends = append(plan.sends, sendPiece{step: 0, block: r, length: size, from: fromInput})
		for index := range r - 1 {
			plan.recvs = append(plan.recvs, recvPiece{step: index, block: r - 1 - index, length: size, staging: "relay", offset: int64(index) * size})
			plan.sends = append(plan.sends, sendPiece{step: index + 1, block: r - 1 - index, length: size, from: fromRecv, index: index})
		}
	case CollectiveAllgather:
		plan.result = int64(p) * size
		plan.copies = []localCopy{{partial: -1, to: int64(r) * size, length: size}}
		for t := range p - 1 {
			send := sendPiece{step: t, block: mod(r - t), length: size, from: fromInput}
			if t > 0 {
				send.from, send.index = fromRecv, t-1
			}
			plan.sends = append(plan.sends, send)
			block := mod(r - t - 1)
			plan.recvs = append(plan.recvs, recvPiece{step: t, block: block, length: size, offset: int64(block) * size})
		}
	case CollectiveAllreduce:
		plan.result = size
		if p == 1 {
			plan.copies = []localCopy{{partial: -1, length: size}}
			return plan
		}
		span := func(block int) (int64, int64) {
			low, high := segment(size, p, block)
			return low, high - low
		}

		for s := range p - 1 {
			block := mod(r - s)
			low, length := span(block)
			send := sendPiece{step: s, block: block, length: length, from: fromInput, offset: low}
			if s > 0 {
				send.from, send.index, send.offset = fromPartial, s-1, 0
			}
			plan.sends = append(plan.sends, send)
			block = mod(r - s - 1)
			_, length = span(block)
			plan.recvs = append(plan.recvs, recvPiece{step: s, block: block, length: length, staging: "in-" + strconv.Itoa(s), combine: true})
		}

		low, length := span(mod(r + 1))
		plan.copies = []localCopy{{partial: p - 2, to: low, length: length}}
		for t := range p - 1 {
			step := p - 1 + t
			block := mod(r + 1 - t)
			_, length := span(block)
			send := sendPiece{step: step, block: block, length: length, from: fromPartial, index: p - 2}
			if t > 0 {
				send.from, send.index = fromRecv, p-1+t-1
			}
			plan.sends = append(plan.sends, send)
			block = mod(r - t)
			low, length = span(block)
			plan.recvs = append(plan.recvs, recvPiece{step: step, block: block, length: length, offset: low})
		}
	}
	return plan
}

type seatCollective struct {
	calls     []*collectiveCall
	ahead     *collectiveFrame
	aheadFrom any
	abort     *collectiveFrame
	abortTo   string
}

func (s *localSeat) collective(name string) *seatCollective {
	if s.collectives == nil {
		s.collectives = map[string]*seatCollective{}
	}
	state := s.collectives[name]
	if state == nil {
		state = &seatCollective{}
		s.collectives[name] = state
	}
	return state
}

type collectiveCall struct {
	lanes *Lanes
	seat  *localSeat
	spec  *collectiveLane
	state *seatCollective
	tag   string
	path  string

	started    bool
	epoch      uint64
	members    []string
	rank       int
	ring       [8]byte
	prev, next string
	size       int64
	root       *os.Root
	input      *os.File

	plan      *callPlan
	result    *os.File
	staging   map[string]*os.File
	written   []int64
	partials  map[int]*os.File
	combining *combineWait
	inPair    *inPair
	inStream  *InStream
	outPair   *inPair
	outStream *OutStream
	failure   string
	stopped   bool
}

type combineWait struct {
	request *SocketCombineRequest
	length  int64
	file    *os.File
}

func (c *collectiveCall) folder() string {
	return path.Join(CollectiveFolder, c.spec.Name, c.tag)
}

func (c *collectiveCall) over() bool {
	return c.failure != "" || c.stopped || c.lanes.closed
}

func (c *collectiveCall) wait() { c.lanes.collectiveCond.Wait() }

func (l *Lanes) collectiveCallLocked(seat *localSeat, message *SocketCollective) error {
	spec := l.collectives[message.Name]
	if spec == nil {
		return breach("collective %s is not a lane collective of the plan", message.Name)
	}
	state := seat.collective(spec.Name)
	for _, call := range state.calls {
		if call.tag == message.Tag {
			return breach("collective %s: call %s is still running", spec.Name, message.Tag)
		}
	}
	call := &collectiveCall{lanes: l, seat: seat, spec: spec, state: state, tag: message.Tag, path: message.Path, size: -1}
	if folder := call.folder() + "/"; len(call.path) >= len(folder) && call.path[:len(folder)] == folder {
		return breach("collective %s: call %s reads its own folder %s", spec.Name, call.tag, folder)
	}
	state.calls = append(state.calls, call)
	if len(state.calls) == 1 {
		return l.startCallsLocked(state)
	}
	return nil
}

func (l *Lanes) startCallsLocked(state *seatCollective) error {
	for len(state.calls) > 0 && !state.calls[0].started {
		call := state.calls[0]
		call.started = true
		failure, err := l.prepareCallLocked(call)
		if err != nil {
			state.calls = state.calls[1:]
			return err
		}
		if failure == "" {
			go call.run()
			return nil
		}
		state.calls = state.calls[1:]
		call.seat.sendLocked(&SocketCollectiveFailed{Type: SocketCollectiveFailedType, Name: call.spec.Name, Tag: call.tag, Reason: failure}, nil, -1)
	}
	return nil
}

func (l *Lanes) prepareCallLocked(c *collectiveCall) (string, error) {
	seatID := c.seat.id
	entry := l.seats[seatID]
	if l.directory == nil || entry == nil || l.lost[seatID] {

		return CollectiveFailedEpochFenced, nil
	}
	if _, found := entry.Groups[c.spec.Group]; !found {
		return "", breach("collective %s: seat %s sits in no instance of group %s", c.spec.Name, seatID, c.spec.Group)
	}
	members, ok := l.ringLocked(c.spec, seatID)
	if !ok {
		l.config.Logf("runstream: collective %s: the ring of %s is not one of at most %d seats", c.spec.Name, seatID, CollectiveMaxSeats)
		return CollectiveFailedNotSupported, nil
	}
	for _, member := range members {
		if l.lost[member] {
			return CollectiveFailedPeerLost, nil
		}
	}
	c.epoch, c.members, c.ring = l.directory.Epoch, members, ringDigest(members)
	c.rank = slices.Index(members, seatID)
	p := len(members)
	c.prev, c.next = members[(c.rank+p-1)%p], members[(c.rank+1)%p]
	root, err := os.OpenRoot(c.seat.workspace)
	if err != nil {
		l.config.Logf("runstream: collective %s: the workspace of %s: %v", c.spec.Name, seatID, err)
		return CollectiveFailedNotSupported, nil
	}
	c.root = root
	if c.spec.Op == CollectiveBroadcast && c.rank > 0 {

		return "", nil
	}
	input, err := root.Open(c.path)
	if err != nil {
		root.Close()
		return "", breach("collective %s: call %s: the file %s: %v", c.spec.Name, c.tag, c.path, err)
	}
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() {
		input.Close()
		root.Close()
		return "", breach("collective %s: call %s: %s is not a file", c.spec.Name, c.tag, c.path)
	}
	size := info.Size()
	total := size
	if c.spec.Op == CollectiveGather || c.spec.Op == CollectiveAllgather {
		total = size * int64(p)
	}
	if total > int64(c.spec.MaxBytes) {
		input.Close()
		root.Close()
		return "", breach("collective %s: a call of %d bytes (at most %d)", c.spec.Name, total, c.spec.MaxBytes)
	}
	c.input, c.size = input, size
	return "", nil
}

func (l *Lanes) ringLocked(c *collectiveLane, seat string) ([]string, bool) {
	next := l.rings[c.Name]
	members := []string{seat}
	for at := next[seat]; at != "" && at != seat; at = next[at] {
		if len(members) == CollectiveMaxSeats {
			return nil, false
		}
		members = append(members, at)
	}
	if len(members) > 1 && next[members[len(members)-1]] != seat {
		return nil, false
	}
	first := 0
	for index, member := range members {
		if l.order[member] < l.order[members[first]] {
			first = index
		}
	}
	return append(members[first:], members[:first]...), true
}

func (c *collectiveCall) run() {
	l := c.lanes
	l.mu.Lock()
	if c.size >= 0 {
		if err := c.setupLocked(); err != nil {
			l.config.Logf("runstream: collective %s: call %s of %s: %v", c.spec.Name, c.tag, c.seat.id, err)
			c.failLocked(CollectiveFailedNotSupported)
		}
	}
	l.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.sendLoop()
	}()
	c.receiveLoop()
	<-done
	c.finish()
}

func (c *collectiveCall) setupLocked() error {
	plan := planCall(c.spec.Op, len(c.members), c.rank, c.size)
	if err := c.root.MkdirAll(c.folder(), 0o755); err != nil {
		return err
	}
	c.staging = map[string]*os.File{}
	if !plan.inputResult {
		result, err := c.root.OpenFile(path.Join(c.folder(), "result"), os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
		if err != nil {
			return err
		}
		c.result = result
		if err := result.Truncate(plan.result); err != nil {
			return err
		}
	}
	for _, piece := range plan.recvs {
		if piece.staging == "" || c.staging[piece.staging] != nil {
			continue
		}
		file, err := c.root.OpenFile(path.Join(c.folder(), piece.staging), os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
		if err != nil {
			return err
		}
		c.staging[piece.staging] = file
	}
	c.written = make([]int64, len(plan.recvs))
	c.partials = map[int]*os.File{}
	c.plan = &plan
	c.lanes.collectiveCond.Broadcast()
	return nil
}

func (c *collectiveCall) sendLoop() {
	l := c.lanes
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(c.members) < 2 {
		return
	}

	for !c.over() {
		l.flushCollectiveAbortsLocked()
		if c.plan != nil && c.state.abort == nil {
			break
		}
		c.wait()
	}
	if !c.sendFrameLocked(&collectiveFrame{kind: collectiveBegin, tag: c.tag, epoch: c.epoch, ring: c.ring, size: uint64(c.size)}) {
		return
	}
	for _, piece := range c.plan.sends {
		for offset := int64(0); offset < piece.length; {
			length := min(int64(CollectiveFrameBytes), piece.length-offset)
			file, at := c.sourceLocked(piece, offset+length)
			for file == nil && !c.over() {
				c.wait()
				file, at = c.sourceLocked(piece, offset+length)
			}
			if c.over() {
				return
			}
			payload := make([]byte, length)
			l.mu.Unlock()
			_, err := file.ReadAt(payload, at+offset)
			l.mu.Lock()
			if err != nil {
				l.config.Logf("runstream: collective %s: call %s of %s: %v", c.spec.Name, c.tag, c.seat.id, err)
				c.failLocked(CollectiveFailedNotSupported)
				return
			}
			frame := &collectiveFrame{kind: collectiveData, tag: c.tag, step: uint16(piece.step), block: uint16(piece.block), offset: uint64(offset), payload: payload}
			if !c.sendFrameLocked(frame) {
				return
			}
			offset += length
		}
	}
}

func (c *collectiveCall) sourceLocked(piece sendPiece, through int64) (*os.File, int64) {
	switch piece.from {
	case fromInput:
		return c.input, piece.offset
	case fromPartial:
		return c.partials[piece.index], 0
	default:
		received := c.plan.recvs[piece.index]
		if c.written[piece.index] < through {
			return nil, 0
		}
		return c.receivedFile(received), received.offset
	}
}

func (c *collectiveCall) receivedFile(piece recvPiece) *os.File {
	if piece.staging != "" {
		return c.staging[piece.staging]
	}
	return c.result
}

func (c *collectiveCall) sendFrameLocked(frame *collectiveFrame) bool {
	l := c.lanes
	for !c.over() {
		switch l.collectiveTrySendLocked(c.spec, c.seat.id, c.next, frame, &c.outPair, &c.outStream) {
		case sendDone:
			return true
		case sendGone:
			c.failLocked(CollectiveFailedPeerLost)
			return false
		}
		c.wait()
	}
	return false
}

const (
	sendWait = iota
	sendDone
	sendGone
)

func (l *Lanes) collectiveTrySendLocked(spec *collectiveLane, from, to string, frame *collectiveFrame, pair **inPair, out **OutStream) int {
	descriptor := frame.descriptor()
	if l.local[to] != nil {
		current := l.openPairLocked(spec.lane, from, to)
		if pair != nil && *pair != nil && ((*pair).closed || (current != nil && current != *pair)) {
			return sendGone
		}
		if current == nil {
			return sendWait
		}
		if pair != nil {
			*pair = current
		}
		if !current.canSend(len(frame.payload)) {
			return sendWait
		}
		if _, err := l.acceptLocked(current, &keptFrame{commit: descriptor, payload: frame.payload}, false, false); err != nil {
			return sendGone
		}
		return sendDone
	}
	current := l.outLocked(spec.lane, from, to)
	if out != nil && *out != nil && ((*out).Ended() || (current != nil && current != *out)) {
		return sendGone
	}
	if current == nil {
		return sendWait
	}
	if out != nil {
		*out = current
	}
	if !current.CanSend(len(frame.payload)) {
		return sendWait
	}
	if _, err := current.TrySend(Frame{Commit: descriptor, Payload: frame.payload}); err != nil {
		if errors.Is(err, ErrNoCredit) {
			return sendWait
		}
		return sendGone
	}
	return sendDone
}

func (l *Lanes) flushCollectiveAbortsLocked() {
	for _, seat := range l.local {
		for name, state := range seat.collectives {
			if state.abort == nil {
				continue
			}
			spec := l.collectives[name]
			if l.rings[name][seat.id] != state.abortTo {

				state.abort = nil
				continue
			}
			if l.collectiveTrySendLocked(spec, seat.id, state.abortTo, state.abort, nil, nil) != sendWait {
				state.abort = nil
			}
		}
	}
}

func (c *collectiveCall) receiveLoop() {
	l := c.lanes
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(c.members) > 1 && !c.readBeginLocked() {
		return
	}
	if c.plan == nil && !c.over() {
		if err := c.setupLocked(); err != nil {
			l.config.Logf("runstream: collective %s: call %s of %s: %v", c.spec.Name, c.tag, c.seat.id, err)
			c.failLocked(CollectiveFailedNotSupported)
		}
	}
	if c.over() {
		return
	}
	for index, piece := range c.plan.recvs {
		for c.written[index] < piece.length {
			frame := c.nextFrameLocked()
			if frame == nil {
				return
			}
			written := c.written[index]
			length := min(int64(CollectiveFrameBytes), piece.length-written)
			if frame.kind != collectiveData || int(frame.step) != piece.step || int(frame.block) != piece.block ||
				frame.offset != uint64(written) || int64(len(frame.payload)) != length {
				c.failLocked(CollectiveFailedMismatch)
				return
			}
			file := c.receivedFile(piece)
			l.mu.Unlock()
			_, err := file.WriteAt(frame.payload, piece.offset+written)
			l.mu.Lock()
			if err != nil {
				l.config.Logf("runstream: collective %s: call %s of %s: %v", c.spec.Name, c.tag, c.seat.id, err)
				c.failLocked(CollectiveFailedNotSupported)
				return
			}
			c.written[index] += length
			l.collectiveCond.Broadcast()
			if c.over() {
				return
			}
		}
		if piece.combine && !c.combineLocked(piece) {
			return
		}
	}
	for _, copied := range c.plan.copies {
		source, at := c.input, copied.from
		if copied.partial >= 0 {
			source, at = c.partials[copied.partial], 0
		}
		if copied.length == 0 {
			continue
		}
		l.mu.Unlock()
		_, err := io.Copy(io.NewOffsetWriter(c.result, copied.to), io.NewSectionReader(source, at, copied.length))
		l.mu.Lock()
		if err != nil {
			l.config.Logf("runstream: collective %s: call %s of %s: %v", c.spec.Name, c.tag, c.seat.id, err)
			c.failLocked(CollectiveFailedNotSupported)
			return
		}
	}
}

func (c *collectiveCall) readBeginLocked() bool {
	for !c.over() {
		frame, gone := c.lanes.collectivePeekLocked(c)
		switch {
		case gone:
			c.failLocked(CollectiveFailedPeerLost)
		case frame == nil:
			c.wait()
		case frame.kind == collectiveData:
			c.state.ahead = nil
		case frame.ring != c.ring && frame.epoch < c.epoch:
			c.state.ahead = nil
		case frame.ring != c.ring:
			c.wait()
		case frame.kind == collectiveAbort:
			c.state.ahead = nil
			if frame.tag == c.tag {
				c.failLocked(frame.reason)
			}
		default:
			c.state.ahead = nil
			size := int64(frame.size)
			switch {
			case frame.tag != c.tag || frame.size > uint64(c.spec.MaxBytes):
				c.failLocked(CollectiveFailedMismatch)
			case c.spec.Op == CollectiveBroadcast && c.size < 0:
				c.size = size
			case size != c.size:
				c.failLocked(CollectiveFailedMismatch)
			}
			return !c.over()
		}
	}
	return false
}

func (c *collectiveCall) nextFrameLocked() *collectiveFrame {
	for !c.over() {
		frame, gone := c.lanes.collectivePeekLocked(c)
		switch {
		case gone:
			c.failLocked(CollectiveFailedPeerLost)
		case frame == nil:
			c.wait()
		case frame.kind != collectiveData && frame.ring != c.ring && frame.epoch > c.epoch:
			c.wait()
		case frame.kind == collectiveBegin:
			c.failLocked(CollectiveFailedPeerLost)
		case frame.kind == collectiveAbort:
			c.state.ahead = nil
			c.failLocked(frame.reason)
		default:
			c.state.ahead = nil
			return frame
		}
	}
	return nil
}

func (l *Lanes) collectivePeekLocked(c *collectiveCall) (*collectiveFrame, bool) {
	state := c.state
	key := pairKey{c.spec.Name, c.prev, c.seat.id}
	var commit, payload []byte
	if l.local[c.prev] != nil {
		pair := c.inPair
		if pair == nil {
			if pair = l.pairs[key]; pair == nil {
				return nil, false
			}
			c.inPair = pair
		}
		if state.ahead != nil && state.aheadFrom == any(pair) {
			return state.ahead, false
		}
		state.ahead = nil
		if len(pair.queue) == 0 {
			return nil, pair.closed
		}
		delivery := pair.queue[0]
		pair.queue[0] = nil
		pair.queue = pair.queue[1:]
		l.consumedLocked(pair, delivery.seq, len(delivery.payload))
		commit, payload = delivery.commit, delivery.payload
		state.aheadFrom = pair
	} else {
		in := c.inStream
		if in == nil {
			source := l.collectiveIns[key]
			if source == nil {
				return nil, false
			}
			in = source.stream
			c.inStream = in
		}
		if state.ahead != nil && state.aheadFrom == any(in) {
			return state.ahead, false
		}
		state.ahead = nil
		delivery, ok, err := in.TryRecv(true)
		if err != nil {
			l.dropCollectiveInLocked(key, in)
			return nil, true
		}
		if !ok {
			return nil, false
		}
		if delivery.Lost != nil {
			return nil, true
		}
		commit, payload = delivery.Header.Commit, delivery.Payload
		state.aheadFrom = in
	}
	frame, err := decodeCollectiveFrame(commit, payload)
	if err != nil {
		l.config.Logf("runstream: collective %s %s→%s: %v", c.spec.Name, c.prev, c.seat.id, err)
		return nil, true
	}
	state.ahead = frame
	return frame, false
}

func (c *collectiveCall) combineLocked(piece recvPiece) bool {
	l := c.lanes
	if piece.length == 0 {

		return true
	}
	own := "own-" + strconv.Itoa(piece.block)
	low, _ := segment(c.size, len(c.members), piece.block)
	l.mu.Unlock()
	err := c.stageOwn(own, low, piece.length)
	l.mu.Lock()
	if err != nil {
		l.config.Logf("runstream: collective %s: call %s of %s: %v", c.spec.Name, c.tag, c.seat.id, err)
		c.failLocked(CollectiveFailedNotSupported)
		return false
	}
	if c.over() {
		return false
	}
	request := &SocketCombineRequest{Type: SocketCombineRequestType, Name: c.spec.Name, Tag: c.tag,
		Chunks: []string{path.Join(c.folder(), piece.staging), path.Join(c.folder(), own)}}
	c.combining = &combineWait{request: request, length: piece.length}
	c.seat.sendLocked(request, nil, -1)
	for !c.over() && c.combining.file == nil {
		c.wait()
	}
	if c.over() {
		return false
	}
	c.partials[piece.step] = c.combining.file
	c.combining = nil
	l.collectiveCond.Broadcast()
	return true
}

func (c *collectiveCall) stageOwn(name string, offset, length int64) error {
	file, err := c.root.OpenFile(path.Join(c.folder(), name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	c.lanes.mu.Lock()
	c.staging[name] = file
	c.lanes.mu.Unlock()
	_, err = io.Copy(file, io.NewSectionReader(c.input, offset, length))
	return err
}

func (l *Lanes) combineDoneLocked(seat *localSeat, message *SocketCombineDone) error {
	if l.collectives[message.Name] == nil {
		return breach("combine.done names %s, not a lane collective of the plan", message.Name)
	}
	var call *collectiveCall
	if state := seat.collectives[message.Name]; state != nil && len(state.calls) > 0 {
		call = state.calls[0]
	}
	if call == nil || call.tag != message.Tag || call.combining == nil || call.combining.file != nil || call.over() {
		return nil
	}
	file, err := call.root.Open(message.Path)
	if err != nil {
		return breach("combine.done of collective %s call %s: %v", message.Name, message.Tag, err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != call.combining.length {
		file.Close()
		return breach("combine.done of collective %s call %s: %s is not a chunk of %d bytes", message.Name, message.Tag, message.Path, call.combining.length)
	}
	call.combining.file = file
	l.collectiveCond.Broadcast()
	return nil
}

func (c *collectiveCall) failLocked(reason string) {
	if c.over() {
		return
	}
	c.failure = reason
	if len(c.members) > 1 {
		c.state.abort, c.state.abortTo = &collectiveFrame{kind: collectiveAbort, tag: c.tag, epoch: c.epoch, ring: c.ring, reason: reason}, c.next
	}
	c.lanes.wakeCollectivesLocked()
}

func (c *collectiveCall) finish() {
	l := c.lanes
	l.mu.Lock()
	files := []*os.File{c.input, c.result}
	for _, file := range c.staging {
		files = append(files, file)
	}
	for _, file := range c.partials {
		if file != c.input {
			files = append(files, file)
		}
	}
	if c.combining != nil {
		files = append(files, c.combining.file)
		c.combining = nil
	}
	failure, stopped := c.failure, c.stopped || l.closed
	stagingNames := make([]string, 0, len(c.staging))
	for name := range c.staging {
		stagingNames = append(stagingNames, name)
	}
	l.mu.Unlock()
	for _, file := range files {
		if file != nil {
			file.Close()
		}
	}
	for _, name := range stagingNames {
		_ = c.root.Remove(path.Join(c.folder(), name))
	}
	result := c.path
	if c.plan == nil || !c.plan.inputResult {
		result = path.Join(c.folder(), "result")
		if failure != "" || stopped {
			_ = c.root.Remove(result)
		}
	}
	c.root.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	if index := slices.Index(c.state.calls, c); index >= 0 {
		c.state.calls = slices.Delete(c.state.calls, index, index+1)
	}
	if stopped {
		return
	}
	if failure != "" {
		c.seat.sendLocked(&SocketCollectiveFailed{Type: SocketCollectiveFailedType, Name: c.spec.Name, Tag: c.tag, Reason: failure}, nil, -1)
	} else {
		c.seat.sendLocked(&SocketCollectiveDone{Type: SocketCollectiveDoneType, Name: c.spec.Name, Tag: c.tag, Path: result}, nil, -1)
	}
	if err := l.startCallsLocked(c.state); err != nil {
		l.breachLocked(c.seat, err)
	}
}

func (l *Lanes) wakeCollectivesLocked() {
	l.flushCollectiveAbortsLocked()
	l.collectiveCond.Broadcast()
}

func (l *Lanes) fenceCollectivesLocked() {
	for _, seat := range l.local {
		for _, state := range seat.collectives {
			for _, call := range state.calls {
				if !call.started || call.over() {
					continue
				}
				if l.seats[seat.id] == nil {
					call.failLocked(CollectiveFailedEpochFenced)
					continue
				}
				if members, ok := l.ringLocked(call.spec, seat.id); !ok || !slices.Equal(members, call.members) {
					call.failLocked(CollectiveFailedEpochFenced)
				}
			}
		}
	}
	l.wakeCollectivesLocked()
}

func (l *Lanes) loseCollectivesLocked(lost string) {
	for _, seat := range l.local {
		for _, state := range seat.collectives {
			for _, call := range state.calls {
				if call.started && slices.Contains(call.members, lost) {
					call.failLocked(CollectiveFailedPeerLost)
				}
			}
		}
	}
	l.wakeCollectivesLocked()
}

func (s *localSeat) stopCollectivesLocked() {
	for _, state := range s.collectives {
		for _, call := range state.calls {
			call.stopped = true
		}
		state.calls = slices.DeleteFunc(state.calls, func(call *collectiveCall) bool { return !call.started })
	}
	s.owner.collectiveCond.Broadcast()
}

func (s *localSeat) resendCombinesLocked() {
	for _, state := range s.collectives {
		if len(state.calls) > 0 {
			if call := state.calls[0]; call.combining != nil && call.combining.file == nil {
				s.sendLocked(call.combining.request, nil, -1)
			}
		}
	}
}

func (l *Lanes) breachLocked(seat *localSeat, err error) {
	seat.stopCollectivesLocked()
	conn := seat.conn
	if conn == nil {
		return
	}
	seat.conn, seat.credits = nil, 0
	go func() {
		conn.close()
		l.config.ProtocolError(seat.id, err)
	}()
}

func (l *Lanes) dropCollectiveInLocked(key pairKey, in *InStream) {
	if source := l.collectiveIns[key]; source != nil && source.stream == in {
		delete(l.collectiveIns, key)
		delete(l.ins, in.ID())
	}
}
