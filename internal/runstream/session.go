package runstream

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

type Session struct {
	host      *Host
	peer      string
	carrier   string
	peerSeats map[string]bool

	attached atomic.Bool

	mu         sync.Mutex
	link       *link
	lastLink   *link
	detachedAt time.Time
	out        map[[16]byte]*OutStream
	in         map[[16]byte]*InStream
	closedIn   map[[16]byte]bool
	accepted   []*InStream
	acceptCh   chan struct{}
	closed     bool

	control []controlItem
	ready   []*OutStream

	events     []Event
	delivering bool
	eventsWake chan struct{}
	done       chan struct{}
}

type controlItem struct {
	data   []byte
	credit *InStream
}

type link struct {
	conn     io.ReadWriteCloser
	done     chan struct{}
	ready    chan struct{}
	wake     chan struct{}
	once     sync.Once
	err      error
	draining bool
}

const drainTimeout = time.Second

func newSession(host *Host, config SessionConfig) *Session {
	s := &Session{
		host:       host,
		peer:       config.Peer,
		carrier:    config.Carrier,
		detachedAt: host.config.Now(),
		out:        map[[16]byte]*OutStream{},
		in:         map[[16]byte]*InStream{},
		closedIn:   map[[16]byte]bool{},
		acceptCh:   make(chan struct{}),
		eventsWake: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	if config.PeerSeats != nil {
		s.peerSeats = map[string]bool{}
		for _, seat := range config.PeerSeats {
			s.peerSeats[seat] = true
		}
	}
	go s.tickLoop()
	go s.eventLoop()
	return s
}

func (s *Session) Peer() string { return s.peer }

func (s *Session) Carrier() string { return s.carrier }

func (s *Session) unlock() {
	pending := len(s.events) > 0
	s.mu.Unlock()
	if pending {
		select {
		case s.eventsWake <- struct{}{}:
		default:
		}
	}
}

func (s *Session) wakeWriter() {
	if s.link == nil {
		return
	}
	select {
	case s.link.wake <- struct{}{}:
	default:
	}
}

func (s *Session) eventLoop() {
	for {
		closing := false
		select {
		case <-s.eventsWake:
		case <-s.done:
			closing = true
		}
		s.mu.Lock()
		events := s.events
		s.events = nil
		s.delivering = len(events) > 0
		s.mu.Unlock()
		for _, event := range events {
			s.host.config.Events(event)
		}
		s.mu.Lock()
		s.delivering = false
		s.mu.Unlock()
		if closing {
			return
		}
	}
}

func (s *Session) eventsDeliveredLocked() bool {
	return len(s.events) == 0 && !s.delivering
}

func (s *Session) tickLoop() {
	ticker := time.NewTicker(s.host.config.Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.tick()
		case <-s.done:
			return
		}
	}
}

func (s *Session) tick() {
	s.mu.Lock()
	defer s.unlock()
	now := s.host.config.Now()
	for _, o := range s.out {
		if o.state == stateClosed {
			continue
		}
		if s.link == nil && now.Sub(later(s.detachedAt, o.created)) > o.lane.Resume {
			o.loseUnackedLocked(LostResumeExpired, false)
			o.endLocked(LostResumeExpired)
			continue
		}
		o.evictLocked(now)
		o.maybeProposeLocked(now, true)
	}
	for _, in := range s.in {
		if !in.ended && s.link == nil && now.Sub(later(s.detachedAt, in.created)) > in.lane.Resume {
			in.endLocked(LostResumeExpired)
		}
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (s *Session) Attach(conn io.ReadWriteCloser) error {
	s.attached.Store(true)
	s.mu.Lock()
	if s.closed {
		s.unlock()
		conn.Close()
		return ErrHostClosed
	}
	if s.link != nil {
		s.dropLinkLocked(s.link, errors.New("runstream: replaced by a new link"))
	}
	l := &link{conn: conn, done: make(chan struct{}), ready: make(chan struct{}), wake: make(chan struct{}, 1)}
	s.link = l
	s.control = nil
	s.ready = nil
	grants := s.host.grantsFor(s.carrier, s.peerSeats)
	first := grants[:min(len(grants), MaxGrants)]
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		s.unlock()
		return err
	}
	hello := &Hello{Type: TypeHello, SchemaVersion: SchemaVersion, RunID: s.host.config.RunID, FromHost: s.host.config.HostID, ToHost: s.peer, Carrier: s.carrier, Nonce: hex.EncodeToString(nonce), Grants: append([]PairGrant{}, first...)}
	s.sendControlLocked(hello)
	for index := range grants[len(first):] {
		s.sendControlLocked(&grants[len(first)+index])
	}
	s.unlock()
	go s.writeLoop(l)
	go s.readLoop(l)
	select {
	case <-l.ready:
		return nil
	case <-l.done:
		return l.err
	}
}

func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return
	}
	s.closed = true
	ready := s.linkReadyLocked()
	for _, o := range s.out {
		if ready {
			s.sendControlLocked(&Close{Type: TypeClose, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: hex.EncodeToString(o.id[:]), Reason: CloseRunTerminal})
		}
		o.endLocked(CloseRunTerminal)
	}
	for _, in := range s.in {
		if ready {
			s.sendControlLocked(&Close{Type: TypeClose, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: hex.EncodeToString(in.id[:]), Reason: CloseRunTerminal})
		}
		in.endLocked(CloseRunTerminal)
	}
	if l := s.link; l != nil {
		if ready {
			l.draining = true
			s.ready = nil
			s.wakeWriter()
			time.AfterFunc(drainTimeout, func() { s.linkFailed(l, ErrHostClosed) })
		} else {
			s.dropLinkLocked(l, ErrHostClosed)
		}
	}
	close(s.acceptCh)
	s.acceptCh = make(chan struct{})
	close(s.done)
	s.unlock()
}

func (s *Session) Open(lane, fromSeat, toSeat string) (*OutStream, error) {
	config, found := s.host.lanes[lane]
	if !found {
		return nil, fmt.Errorf("runstream: unknown lane %s", lane)
	}
	if !s.host.isLocal(fromSeat) {
		return nil, fmt.Errorf("%w: %s", ErrNotLocalSeat, fromSeat)
	}
	if s.peerSeats != nil && !s.peerSeats[toSeat] {
		return nil, fmt.Errorf("runstream: %s is not a seat of %s", toSeat, s.peer)
	}
	epoch := s.host.Epoch()
	grant, found := s.host.grant(lane, fromSeat, toSeat, epoch, s.carrier)
	if !found {
		return nil, fmt.Errorf("%w: %s %s→%s at epoch %d", ErrNoGrant, lane, fromSeat, toSeat, epoch)
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.unlock()
	if s.closed {
		return nil, ErrHostClosed
	}
	now := s.host.config.Now()
	o := &OutStream{
		session: s, lane: config, from: fromSeat, to: toSeat, id: id, epoch: epoch, created: now,
		nextSeq: 1, head: ChainGenesis(s.host.config.RunID, lane, fromSeat, toSeat, id), lastReceiptAt: now, changed: make(chan struct{}),
		rate: float64(PairRate(config, s.carrier)), refilledAt: time.Now(),
	}
	o.tokens = max(float64(MaxChunkBytes), o.rate/10)
	s.out[id] = o
	if s.linkReadyLocked() {
		s.sendControlLocked(&grant)
		s.sendControlLocked(o.openMessage(false))
	}
	return o, nil
}

func (o *OutStream) openMessage(resume bool) *Open {
	open := &Open{Type: TypeOpen, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, Epoch: o.epoch, StreamID: hex.EncodeToString(o.id[:])}
	if resume {
		acked := o.acked
		open.ResumeAfterSeq = &acked
	}
	return open
}

func (s *Session) Accept(ctx context.Context) (*InStream, error) {
	s.mu.Lock()
	for len(s.accepted) == 0 {
		if s.closed {
			s.unlock()
			return nil, ErrHostClosed
		}
		wait := s.acceptCh
		s.unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.mu.Lock()
	}
	in := s.accepted[0]
	s.accepted = s.accepted[1:]
	s.unlock()
	return in, nil
}

func (s *Session) linkReadyLocked() bool {
	if s.link == nil {
		return false
	}
	select {
	case <-s.link.ready:
		return true
	default:
		return false
	}
}

func (s *Session) sendControlLocked(message any) {
	if s.link == nil {
		return
	}
	data, err := EncodeControl(message)
	if err != nil {
		s.dropLinkLocked(s.link, err)
		return
	}
	s.control = append(s.control, controlItem{data: data})
	s.wakeWriter()
}

func (s *Session) queueCreditLocked(in *InStream) {
	if in.creditQueued || !s.linkReadyLocked() {
		return
	}
	in.creditQueued = true
	s.control = append(s.control, controlItem{credit: in})
	s.wakeWriter()
}

func (s *Session) markReadyLocked(o *OutStream) {
	if !o.inReady && len(o.queue) > 0 && s.link != nil {
		o.inReady = true
		s.ready = append(s.ready, o)
		s.wakeWriter()
	}
}

func (s *Session) nextRecordLocked() (byte, [][]byte, bool, time.Duration) {
	for len(s.control) > 0 {
		item := s.control[0]
		s.control[0] = controlItem{}
		s.control = s.control[1:]
		if item.credit == nil {
			return RecordControl, [][]byte{item.data}, true, 0
		}
		item.credit.creditQueued = false
		if item.credit.ended {
			continue
		}
		data, err := EncodeControl(item.credit.credit())
		if err != nil {
			continue
		}
		return RecordControl, [][]byte{data}, true, 0
	}
	now := time.Now()
	wait := time.Duration(0)
	for count := len(s.ready); count > 0; count-- {
		o := s.ready[0]
		s.ready = s.ready[1:]
		if o.state != stateStreaming || len(o.queue) == 0 {
			o.inReady = false
			continue
		}
		frame := o.queue[0]
		chunk := frame.payload[o.cursor:min(o.cursor+MaxChunkBytes, len(frame.payload))]
		if delay, ok := o.paceLocked(now, len(chunk)); !ok {

			s.ready = append(s.ready, o)
			if wait == 0 || delay < wait {
				wait = delay
			}
			continue
		}
		var kind byte
		var parts [][]byte
		if o.cursor == 0 {
			header := frame.header
			if frame.written {
				header = append([]byte(nil), header...)
				binary.BigEndian.PutUint16(header[flagsOffset:], binary.BigEndian.Uint16(header[flagsOffset:])|FlagRetransmit)
			}
			kind, parts = RecordFrame, [][]byte{o.id[:], header, chunk}
		} else {
			seq := binary.BigEndian.AppendUint64(nil, frame.seq)
			kind, parts = RecordChunk, [][]byte{o.id[:], seq, chunk}
		}
		o.cursor += len(chunk)
		if o.cursor >= len(frame.payload) {
			if !frame.written {
				frame.written = true
				frame.at = s.host.config.Now()
			}
			o.queue[0] = nil
			o.queue = o.queue[1:]
			o.cursor = 0
		}
		if len(o.queue) > 0 {
			s.ready = append(s.ready, o)
		} else {
			o.inReady = false
		}
		return kind, parts, true, 0
	}
	return 0, nil, false, wait
}

func (s *Session) writeLoop(l *link) {
	pace := time.NewTimer(time.Hour)
	pace.Stop()
	defer pace.Stop()
	for {
		s.mu.Lock()
		if s.link != l {
			s.unlock()
			return
		}
		kind, parts, ok, wait := s.nextRecordLocked()
		if !ok && l.draining {
			s.dropLinkLocked(l, ErrHostClosed)
			s.unlock()
			return
		}
		s.unlock()
		if !ok {
			var paced <-chan time.Time
			if wait > 0 {
				pace.Reset(wait)
				paced = pace.C
			}
			select {
			case <-l.wake:
			case <-paced:
			case <-l.done:
			}
			if wait > 0 && !pace.Stop() {
				select {
				case <-pace.C:
				default:
				}
			}
			select {
			case <-l.done:
				return
			default:
			}
			continue
		}
		if err := writeRecord(l.conn, kind, parts...); err != nil {
			s.linkFailed(l, err)
			return
		}
	}
}

func (s *Session) readLoop(l *link) {
	buffer := make([]byte, 0, 64<<10)
	helloed := false
	for {
		kind, body, err := readRecord(l.conn, buffer)
		buffer = body[:0]
		if err != nil {
			s.linkFailed(l, err)
			return
		}
		s.mu.Lock()
		switch {
		case s.link == l && !helloed:
			err = s.helloLocked(l, kind, body)
			helloed = err == nil
		case s.link == l:
			err = s.recordLocked(kind, body)
		case s.link == nil && s.lastLink == l && helloed:

			s.finalRecordLocked(kind, body)
		default:
			s.unlock()
			return
		}
		s.unlock()
		if err != nil {
			s.linkFailed(l, err)
			return
		}
	}
}

func (s *Session) linkFailed(l *link, err error) {
	s.mu.Lock()
	if s.link == l {
		s.dropLinkLocked(l, err)
	}
	s.unlock()
}

func (s *Session) dropLinkLocked(l *link, err error) {
	l.once.Do(func() {
		l.err = err
		close(l.done)
		l.conn.Close()
	})
	if s.link != l {
		return
	}
	s.link = nil
	s.lastLink = l
	s.detachedAt = s.host.config.Now()
	s.control = nil
	s.ready = nil
	for _, o := range s.out {
		o.queue = nil
		o.cursor = 0
		o.inReady = false
		if o.state == stateStreaming {
			o.state = stateOpening
		}
	}
	for _, in := range s.in {
		in.assembly = nil
		in.creditQueued = false
	}
}

func (s *Session) helloLocked(l *link, kind byte, body []byte) error {
	if kind != RecordControl {
		return errors.New("runstream: the first record is not a hello")
	}
	message, issues := DecodeControl(body)
	if len(issues) > 0 {
		return issues
	}
	hello, ok := message.(*Hello)
	if !ok {
		return errors.New("runstream: the first record is not a hello")
	}
	config := s.host.config
	switch {
	case hello.RunID != config.RunID:
		return fmt.Errorf("runstream: hello for run %s", hello.RunID)
	case hello.FromHost != s.peer || hello.ToHost != config.HostID:
		return fmt.Errorf("runstream: hello from %s to %s on the link of %s", hello.FromHost, hello.ToHost, s.peer)
	case hello.Carrier != s.carrier:
		return fmt.Errorf("runstream: hello over %s on a %s link", hello.Carrier, s.carrier)
	}
	if err := s.host.AddGrants(hello.Grants...); err != nil {
		return err
	}
	close(l.ready)
	epoch := s.host.Epoch()
	for _, o := range s.out {
		if o.state == stateClosed {
			continue
		}
		if grant, found := s.host.grant(o.lane.Name, o.from, o.to, o.epoch, s.carrier); found && o.epoch >= epoch {
			s.sendControlLocked(&grant)
		}
		o.state = stateOpening
		s.sendControlLocked(o.openMessage(true))
	}
	return nil
}

func (s *Session) finalRecordLocked(kind byte, body []byte) {
	if kind != RecordControl {
		return
	}
	message, issues := DecodeControl(body)
	if len(issues) > 0 {
		return
	}
	switch message.(type) {
	case *Close, *Lost:
		_ = s.controlLocked(message)
	}
}

func (s *Session) recordLocked(kind byte, body []byte) error {
	switch kind {
	case RecordControl:
		message, issues := DecodeControl(body)
		if len(issues) > 0 {
			return issues
		}
		return s.controlLocked(message)
	case RecordFrame, RecordChunk:
		if len(body) < 16 {
			return errRecord
		}
		var id [16]byte
		copy(id[:], body)
		in := s.in[id]
		if in == nil {
			if s.closedIn[id] {
				return nil
			}
			return fmt.Errorf("%w: a frame of an unknown stream", errRecord)
		}
		if kind == RecordFrame {
			return s.frameRecordLocked(in, body[16:])
		}
		return s.chunkRecordLocked(in, body[16:])
	}
	return errRecord
}

func (s *Session) frameRecordLocked(in *InStream, body []byte) error {
	header, size, issues := DecodeHeader(body)
	if len(issues) > 0 {
		return issues
	}
	chunk := body[size:]
	if len(chunk) > MaxChunkBytes || len(chunk) > int(header.Len) || (len(chunk) == 0 && header.Len > 0) {
		return fmt.Errorf("%w: a first chunk of %d bytes for a %d-byte frame", errRecord, len(chunk), header.Len)
	}
	if in.assembly != nil {
		return fmt.Errorf("%w: frame %d before frame %d ended", errRecord, header.Seq, in.assembly.header.Seq)
	}
	if header.Len > in.lane.FrameMaxBytes {
		s.closeInLocked(in, CloseProtocolError)
		return nil
	}
	a := &assembly{header: header, encoded: append([]byte(nil), body[:size]...), payload: make([]byte, header.Len)}
	a.filled = copy(a.payload, chunk)
	return s.assembledLocked(in, a)
}

func (s *Session) chunkRecordLocked(in *InStream, body []byte) error {
	if len(body) < 8 {
		return errRecord
	}
	seq := binary.BigEndian.Uint64(body)
	chunk := body[8:]
	a := in.assembly
	if a == nil {
		if in.ended {
			return nil
		}
		return fmt.Errorf("%w: a chunk of frame %d outside a frame", errRecord, seq)
	}
	remaining := len(a.payload) - a.filled
	if seq != a.header.Seq || len(chunk) == 0 || len(chunk) > MaxChunkBytes || len(chunk) > remaining {
		return fmt.Errorf("%w: chunk of frame %d", errRecord, seq)
	}
	a.filled += copy(a.payload[a.filled:], chunk)
	return s.assembledLocked(in, a)
}

func (s *Session) assembledLocked(in *InStream, a *assembly) error {
	if a.filled < len(a.payload) {
		in.assembly = a
		return nil
	}
	in.assembly = nil
	if err := in.frameLocked(a); err != nil {
		s.closeInLocked(in, CloseProtocolError)
	}
	return nil
}

func (s *Session) controlLocked(message any) error {
	switch message := message.(type) {
	case *Hello:
		return errors.New("runstream: a second hello")
	case *PairGrant:

		_ = s.host.AddGrants(*message)
		return nil
	case *Open:
		return s.openLocked(message)
	case *Credit:
		o, err := s.outFor(message.StreamID, message.Lane, message.FromSeat, message.ToSeat)
		if o == nil || err != nil {
			return err
		}
		if o.state == stateClosed {
			return nil
		}
		if err := o.creditLocked(message); err != nil {
			s.closeOutLocked(o, CloseProtocolError, LostPeerLost)
		}
		return nil
	case *Receipt:
		if message.SigReceiver == nil {
			in, err := s.inFor(message.StreamID, message.Lane, message.FromSeat, message.ToSeat)
			if in == nil || err != nil || in.ended {
				return err
			}
			if err := in.proposalLocked(message); err != nil {
				s.closeInLocked(in, CloseProtocolError)
			}
			return nil
		}
		o, err := s.outFor(message.StreamID, message.Lane, message.FromSeat, message.ToSeat)
		if o == nil || err != nil {
			return err
		}
		if err := o.countersignedLocked(message); err != nil {
			s.closeOutLocked(o, CloseProtocolError, LostPeerLost)
		}
		return nil
	case *Lost:
		in, err := s.inFor(message.StreamID, message.Lane, message.FromSeat, message.ToSeat)
		if in == nil || err != nil {
			return err
		}
		if err := in.lostLocked(message); err != nil {
			s.closeInLocked(in, CloseProtocolError)
		}
		return nil
	case *Close:
		var id [16]byte
		if _, err := hex.Decode(id[:], []byte(message.StreamID)); err != nil {
			return err
		}
		if o := s.out[id]; o != nil {
			if o.lane.Name != message.Lane || o.from != message.FromSeat || o.to != message.ToSeat {
				return errors.New("runstream: close of another pair")
			}
			if o.state != stateClosed {
				reason := LostPeerLost
				if message.Reason == CloseEpochFenced {
					reason = LostEpochFenced
				}
				if message.Reason != CloseDone {
					o.loseUnackedLocked(reason, false)
				}
				o.endLocked(message.Reason)
			}
			return nil
		}
		if in := s.in[id]; in != nil {
			if in.lane.Name != message.Lane || in.from != message.FromSeat || in.to != message.ToSeat {
				return errors.New("runstream: close of another pair")
			}
			in.endLocked(message.Reason)
		}
		return nil
	}
	return fmt.Errorf("runstream: unexpected %T", message)
}

func (s *Session) outFor(streamID, lane, from, to string) (*OutStream, error) {
	var id [16]byte
	if _, err := hex.Decode(id[:], []byte(streamID)); err != nil {
		return nil, err
	}
	o := s.out[id]
	if o == nil {
		return nil, nil
	}
	if o.lane.Name != lane || o.from != from || o.to != to {
		return nil, errors.New("runstream: a message of another pair")
	}
	return o, nil
}

func (s *Session) inFor(streamID, lane, from, to string) (*InStream, error) {
	var id [16]byte
	if _, err := hex.Decode(id[:], []byte(streamID)); err != nil {
		return nil, err
	}
	in := s.in[id]
	if in == nil {
		if s.closedIn[id] {
			return nil, nil
		}
		return nil, errors.New("runstream: a message of an unknown stream")
	}
	if in.lane.Name != lane || in.from != from || in.to != to {
		return nil, errors.New("runstream: a message of another pair")
	}
	return in, nil
}

func (s *Session) openLocked(open *Open) error {
	var id [16]byte
	if _, err := hex.Decode(id[:], []byte(open.StreamID)); err != nil {
		return err
	}
	reply := func(reason string) error {
		s.sendControlLocked(&Close{Type: TypeClose, Lane: open.Lane, FromSeat: open.FromSeat, ToSeat: open.ToSeat, StreamID: open.StreamID, Reason: reason})
		return nil
	}
	if s.closed {
		return reply(CloseRunTerminal)
	}
	lane, found := s.host.lanes[open.Lane]
	if !found || !s.host.isLocal(open.ToSeat) || s.host.isLocal(open.FromSeat) || (s.peerSeats != nil && !s.peerSeats[open.FromSeat]) {
		return reply(CloseGrantRefused)
	}
	in := s.in[id]
	if in != nil && (in.lane.Name != open.Lane || in.from != open.FromSeat || in.to != open.ToSeat) {
		return errors.New("runstream: an open of another pair")
	}
	if in == nil && s.closedIn[id] {
		return reply(CloseStreamUnknown)
	}
	if hostEpoch := s.host.Epoch(); open.Epoch < hostEpoch {

		if _, found := s.host.grant(open.Lane, open.FromSeat, open.ToSeat, hostEpoch, s.carrier); found && in != nil {
			return nil
		}
		if in != nil {
			in.endLocked(CloseEpochFenced)
		}
		return reply(CloseEpochFenced)
	}
	if _, found := s.host.grant(open.Lane, open.FromSeat, open.ToSeat, open.Epoch, s.carrier); !found {
		if in != nil {
			in.endLocked(CloseGrantRefused)
		}
		return reply(CloseGrantRefused)
	}
	if in == nil {
		if open.ResumeAfterSeq != nil && *open.ResumeAfterSeq > 0 {
			return reply(CloseStreamUnknown)
		}
		now := s.host.config.Now()
		in = &InStream{
			session: s, lane: lane, from: open.FromSeat, to: open.ToSeat, id: id, epoch: open.Epoch, created: now,
			head: ChainGenesis(s.host.config.RunID, open.Lane, open.FromSeat, open.ToSeat, id), changed: make(chan struct{}),
		}
		s.in[id] = in
		s.accepted = append(s.accepted, in)
		close(s.acceptCh)
		s.acceptCh = make(chan struct{})
	} else {
		in.epoch = max(in.epoch, open.Epoch)
		in.fenced = false
		in.assembly = nil
	}
	s.queueCreditLocked(in)
	return nil
}

func (s *Session) closeOutLocked(o *OutStream, reason, lostReason string) {
	if o.state == stateClosed {
		return
	}
	o.loseUnackedLocked(lostReason, true)
	s.sendControlLocked(&Close{Type: TypeClose, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: hex.EncodeToString(o.id[:]), Reason: reason})
	o.endLocked(reason)
}

func (s *Session) closeInLocked(in *InStream, reason string) {
	if in.ended {
		return
	}
	s.sendControlLocked(&Close{Type: TypeClose, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: hex.EncodeToString(in.id[:]), Reason: reason})
	in.endLocked(reason)
}

func (s *Session) fence(epoch uint64) {
	s.mu.Lock()
	defer s.unlock()
	for _, o := range s.out {
		if o.state == stateClosed || o.epoch >= epoch {
			continue
		}
		grant, found := s.host.grant(o.lane.Name, o.from, o.to, epoch, s.carrier)
		if !found {
			s.closeOutLocked(o, CloseEpochFenced, LostEpochFenced)
			continue
		}

		o.epoch = epoch
		o.state = stateOpening
		o.queue = nil
		o.cursor = 0
		if s.linkReadyLocked() {
			s.sendControlLocked(&grant)
			s.sendControlLocked(o.openMessage(true))
		}
		o.notifyLocked()
	}
	for _, in := range s.in {
		if in.ended || in.epoch >= epoch {
			continue
		}
		if _, found := s.host.grant(in.lane.Name, in.from, in.to, epoch, s.carrier); found {

			in.fenced = true
			continue
		}
		s.closeInLocked(in, CloseEpochFenced)
	}
}
