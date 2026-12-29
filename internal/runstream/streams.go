package runstream

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

type ledgerEntry struct {
	first, last uint64
	bytes       uint64
	units       uint64
	lost        bool
	head        [32]byte
}

func tally(ledger []ledgerEntry, last uint64) (frames, bytes, units uint64, head [32]byte, count int, ok bool) {
	for index, entry := range ledger {
		if entry.last > last {
			break
		}
		if !entry.lost {
			frames++
			bytes += entry.bytes
			units += entry.units
		}
		if entry.last == last {
			return frames, bytes, units, entry.head, index + 1, true
		}
	}
	return 0, 0, 0, head, 0, false
}

type streamState uint8

const (
	stateOpening streamState = iota
	stateStreaming
	stateClosed
)

type retainedFrame struct {
	seq     uint64
	header  []byte
	payload []byte
	at      time.Time
	written bool
}

type Frame struct {
	Key     uint64
	Payload []byte
	Causes  []Cause
	Commit  []byte
	Units   uint32

	Last bool
}

type OutStream struct {
	session  *Session
	lane     LaneConfig
	from, to string
	id       [16]byte
	epoch    uint64
	created  time.Time

	state       streamState
	closeReason string
	closing     bool

	nextSeq      uint64
	creditFrames uint64
	creditBytes  uint64
	sentBytes    uint64
	acked        uint64
	evicted      uint64
	head         [32]byte

	retained []*retainedFrame
	queue    []*retainedFrame
	cursor   int
	inReady  bool

	ledger        []ledgerEntry
	lastReceipt   uint64
	lastReceiptAt time.Time
	pending       []Receipt

	flushing bool

	rate       float64
	tokens     float64
	refilledAt time.Time

	changed chan struct{}
}

const maxPendingReceipts = 64

func (o *OutStream) notifyLocked() {
	close(o.changed)
	o.changed = make(chan struct{})
}

func (o *OutStream) ID() [16]byte { return o.id }

func (o *OutStream) Lane() string     { return o.lane.Name }
func (o *OutStream) FromSeat() string { return o.from }
func (o *OutStream) ToSeat() string   { return o.to }

func (o *OutStream) ChainHead() [32]byte {
	o.session.mu.Lock()
	defer o.session.mu.Unlock()
	return o.head
}

func (o *OutStream) Acked() uint64 {
	o.session.mu.Lock()
	defer o.session.mu.Unlock()
	return o.acked
}

type Sent struct {
	Seq           uint64
	Header        []byte
	PayloadSHA256 [32]byte
	PrevHead      [32]byte
}

func (o *OutStream) Send(ctx context.Context, frame Frame) (Sent, error) {
	header, err := o.frameHeader(frame)
	if err != nil {
		return Sent{}, err
	}
	s := o.session
	s.mu.Lock()
	for {
		sent, err := o.sendLocked(header, frame)
		if !errors.Is(err, ErrNoCredit) {
			s.unlock()
			return sent, err
		}
		changed := o.changed
		s.unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return Sent{}, ctx.Err()
		}
		s.mu.Lock()
	}
}

func (o *OutStream) TrySend(frame Frame) (Sent, error) {
	header, err := o.frameHeader(frame)
	if err != nil {
		return Sent{}, err
	}
	s := o.session
	s.mu.Lock()
	defer s.unlock()
	return o.sendLocked(header, frame)
}

func (o *OutStream) Ended() bool {
	o.session.mu.Lock()
	defer o.session.mu.Unlock()
	return o.state == stateClosed
}

func (o *OutStream) Free() uint64 {
	o.session.mu.Lock()
	defer o.session.mu.Unlock()
	if o.state == stateClosed || o.creditFrames < o.nextSeq {
		return 0
	}
	return o.creditFrames - o.nextSeq + 1
}

func (o *OutStream) CanSend(size int) bool {
	o.session.mu.Lock()
	defer o.session.mu.Unlock()
	return o.state != stateClosed && !o.closing && o.creditCoversLocked(size)
}

func (o *OutStream) creditCoversLocked(size int) bool {
	return o.nextSeq <= o.creditFrames && o.sentBytes+uint64(size) <= o.creditBytes
}

func (o *OutStream) frameHeader(frame Frame) (FrameHeader, error) {
	header := FrameHeader{Key: frame.Key, Len: uint32(len(frame.Payload)), Causes: frame.Causes, Commit: frame.Commit, Units: frame.Units}
	if frame.Last {
		header.Flags |= FlagLast
	}
	if o.lane.Mode == ModeBytes {
		header.Flags |= FlagBytesMode
	}
	if uint64(len(frame.Payload)) > uint64(o.lane.FrameMaxBytes) {
		return header, fmt.Errorf("runstream: a frame of %d bytes on lane %s (at most %d)", len(frame.Payload), o.lane.Name, o.lane.FrameMaxBytes)
	}
	return header, nil
}

func (o *OutStream) sendLocked(header FrameHeader, frame Frame) (Sent, error) {
	s := o.session
	if o.state == stateClosed || o.closing {
		reason := o.closeReason
		if o.state != stateClosed {
			reason = "closing"
		}
		return Sent{}, fmt.Errorf("%w: %s", ErrClosed, reason)
	}
	if !o.creditCoversLocked(len(frame.Payload)) {
		return Sent{}, ErrNoCredit
	}
	header.Seq = o.nextSeq
	encoded, err := AppendHeader(nil, header)
	if err != nil {
		return Sent{}, err
	}
	o.nextSeq++
	sent := Sent{Seq: header.Seq, Header: encoded, PayloadSHA256: sha256.Sum256(frame.Payload), PrevHead: o.head}
	o.head = ChainStep(o.head, encoded, sent.PayloadSHA256)
	retained := &retainedFrame{seq: header.Seq, header: encoded, payload: frame.Payload}
	o.retained = append(o.retained, retained)
	o.sentBytes += uint64(len(frame.Payload))
	o.ledger = append(o.ledger, ledgerEntry{first: header.Seq, last: header.Seq, bytes: uint64(len(frame.Payload)), units: uint64(frame.Units), head: o.head})
	if o.state == stateStreaming && s.link != nil {
		o.queue = append(o.queue, retained)
		s.markReadyLocked(o)
	}
	return sent, nil
}

func (o *OutStream) Flush() {
	s := o.session
	s.mu.Lock()
	defer s.unlock()
	if o.state == stateClosed {
		return
	}
	o.flushing = true
	o.flushLocked(s.host.config.Now())
}

func (o *OutStream) flushLocked(now time.Time) {
	if !o.flushing || o.state != stateStreaming {
		return
	}
	if o.acked > o.lastReceipt {
		o.proposeLocked(now)
	}
	if o.lastReceipt+1 >= o.nextSeq {
		o.flushing = false
	}
}

func (o *OutStream) Settled() bool {
	s := o.session
	s.mu.Lock()
	defer s.mu.Unlock()
	return (o.state == stateClosed || (o.acked+1 == o.nextSeq && o.lastReceipt == o.acked && len(o.pending) == 0)) && s.eventsDeliveredLocked()
}

func (o *OutStream) End(reason string) {
	s := o.session
	s.mu.Lock()
	defer s.unlock()
	s.closeOutLocked(o, reason, LostPeerLost)
}

func (o *OutStream) paceLocked(now time.Time, size int) (time.Duration, bool) {
	if o.rate <= 0 {
		return 0, true
	}
	burst := max(float64(MaxChunkBytes), o.rate/10)
	if elapsed := now.Sub(o.refilledAt).Seconds(); elapsed > 0 {
		o.tokens = min(burst, o.tokens+elapsed*o.rate)
		o.refilledAt = now
	}
	if o.tokens >= float64(size) {
		o.tokens -= float64(size)
		return 0, true
	}
	return time.Duration((float64(size) - o.tokens) / o.rate * float64(time.Second)), false
}

func (o *OutStream) Close(ctx context.Context) error {
	s := o.session
	s.mu.Lock()
	o.closing = true
	for {
		if o.state == stateClosed {
			reason := o.closeReason
			s.unlock()
			if reason == CloseDone {
				return nil
			}
			return fmt.Errorf("%w: %s", ErrClosed, reason)
		}
		if o.state == stateStreaming && o.acked == o.nextSeq-1 {
			if o.lastReceipt < o.acked {
				o.proposeLocked(s.host.config.Now())
			}
			if len(o.pending) == 0 {
				s.sendControlLocked(&Close{Type: TypeClose, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: hex.EncodeToString(o.id[:]), Reason: CloseDone})
				o.endLocked(CloseDone)
				continue
			}
		}
		changed := o.changed
		s.unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
		s.mu.Lock()
	}
}

func (o *OutStream) endLocked(reason string) {
	if o.state == stateClosed {
		return
	}
	o.state = stateClosed
	o.closeReason = reason
	o.queue = nil
	o.retained = nil
	delete(o.session.out, o.id)
	o.session.events = append(o.session.events, Event{Kind: EventClosed, Sender: true, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: o.id, Reason: reason})
	o.notifyLocked()
}

func (o *OutStream) loseUnackedLocked(reason string, wire bool) {
	if o.acked+1 > o.nextSeq-1 {
		return
	}
	o.loseLocked(o.acked+1, o.nextSeq-1, reason, wire)
}

func (o *OutStream) loseLocked(first, last uint64, reason string, wire bool) {
	var head [32]byte
	for index := range o.ledger {
		entry := &o.ledger[index]
		if entry.first >= first && entry.last <= last && !entry.lost {
			entry.lost = true
			o.sentBytes -= entry.bytes
		}
		if entry.last == last {
			head = entry.head
		}
	}

	kept := o.ledger[:0]
	merged := false
	for _, entry := range o.ledger {
		if entry.first >= first && entry.last <= last {
			if !merged {
				kept = append(kept, ledgerEntry{first: first, last: last, lost: true, head: head})
				merged = true
			}
			continue
		}
		kept = append(kept, entry)
	}
	o.ledger = kept
	o.acked = max(o.acked, last)
	o.dropRetainedLocked(last)
	o.session.events = append(o.session.events, Event{Kind: EventLost, Sender: true, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: o.id, Seq: [2]uint64{first, last}, Reason: reason})
	if wire {
		o.session.sendControlLocked(&Lost{Type: TypeLost, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: hex.EncodeToString(o.id[:]), Seq: [2]uint64{first, last}, Reason: reason, ChainHead: hex.EncodeToString(head[:])})
	}
}

func (o *OutStream) dropRetainedLocked(seq uint64) {
	index := 0
	for index < len(o.retained) && o.retained[index].seq <= seq {
		index++
	}
	o.retained = o.retained[index:]
}

func (o *OutStream) evictLocked(now time.Time) {
	for len(o.retained) > 0 {
		oldest := o.retained[0]
		if !oldest.written || now.Sub(oldest.at) <= o.lane.Resume {
			return
		}
		o.evicted = oldest.seq
		o.retained = o.retained[1:]
	}
}

func (o *OutStream) creditLocked(credit *Credit) error {
	if credit.AckedThroughSeq >= o.nextSeq {
		return fmt.Errorf("acknowledges frame %d, not sent", credit.AckedThroughSeq)
	}
	grew := credit.Frames > o.creditFrames || credit.Bytes > o.creditBytes
	o.creditFrames = max(o.creditFrames, credit.Frames)
	o.creditBytes = max(o.creditBytes, credit.Bytes)
	resuming := o.state == stateOpening
	if credit.AckedThroughSeq > o.acked {
		o.acked = credit.AckedThroughSeq
		o.dropRetainedLocked(o.acked)
	}
	s := o.session
	if resuming {

		if o.evicted > o.acked {
			o.loseLocked(o.acked+1, o.evicted, LostResumeExpired, true)
		}
		o.state = stateStreaming
		o.queue = append(o.queue[:0], o.retained...)
		o.cursor = 0
		s.markReadyLocked(o)
		for index := range o.pending {
			s.sendControlLocked(&o.pending[index])
		}
	}
	now := s.host.config.Now()
	o.maybeProposeLocked(now, false)
	o.flushLocked(now)
	if grew || resuming {
		s.events = append(s.events, Event{Kind: EventCredit, Sender: true, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: o.id})
	}
	o.notifyLocked()
	return nil
}

func (o *OutStream) maybeProposeLocked(now time.Time, timed bool) {
	if o.state != stateStreaming || o.acked <= o.lastReceipt {
		return
	}
	if o.acked-o.lastReceipt >= o.lane.ReceiptEveryFrames || (timed && now.Sub(o.lastReceiptAt) >= o.lane.ReceiptEvery) {
		o.proposeLocked(now)
	}
}

func (o *OutStream) proposeLocked(now time.Time) {
	s := o.session
	frames, bytes, units, head, count, ok := tally(o.ledger, o.acked)
	if !ok {
		return
	}
	receipt := Receipt{
		Type: TypeReceipt, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: hex.EncodeToString(o.id[:]),
		Seq: [2]uint64{o.lastReceipt + 1, o.acked}, Period: ReceiptPeriod(now), Frames: frames, Bytes: bytes, Units: units, ChainHead: hex.EncodeToString(head[:]),
	}
	signature, err := s.host.config.Keys.Sign(o.from, ReceiptSigningText(s.host.config.RunID, receipt))
	if err != nil {
		s.closeOutLocked(o, CloseProtocolError, LostPeerLost)
		return
	}
	receipt.SigSender = base64.StdEncoding.EncodeToString(signature)
	o.ledger = o.ledger[count:]
	o.lastReceipt = o.acked
	o.lastReceiptAt = now
	o.pending = append(o.pending, receipt)
	if len(o.pending) > maxPendingReceipts {
		s.closeOutLocked(o, CloseProtocolError, LostPeerLost)
		return
	}
	s.sendControlLocked(&o.pending[len(o.pending)-1])
}

func (o *OutStream) countersignedLocked(receipt *Receipt) error {
	for index, pending := range o.pending {
		if pending.Seq != receipt.Seq {
			continue
		}
		mine := pending
		mine.SigReceiver = receipt.SigReceiver
		if mine != *receipt {
			return fmt.Errorf("countersigned receipt %v differs", receipt.Seq)
		}
		key, found := o.session.host.config.Keys.SeatKey(o.to)
		if _, receiver := VerifyReceipt(o.session.host.config.RunID, *receipt, nil, key); !found || !receiver {
			return fmt.Errorf("receipt %v: the receiver's signature does not verify", receipt.Seq)
		}
		o.pending = append(o.pending[:index], o.pending[index+1:]...)
		signed := *receipt
		o.session.events = append(o.session.events, Event{Kind: EventReceipt, Sender: true, Lane: o.lane.Name, FromSeat: o.from, ToSeat: o.to, StreamID: o.id, Seq: receipt.Seq, Receipt: &signed})
		o.notifyLocked()
		return nil
	}
	return nil
}

type Delivery struct {
	Header  FrameHeader
	Payload []byte

	Lost *LostRange
}

type LostRange struct {
	Seq    [2]uint64
	Reason string
}

type assembly struct {
	header  FrameHeader
	encoded []byte
	payload []byte
	filled  int
}

type InStream struct {
	session  *Session
	lane     LaneConfig
	from, to string
	id       [16]byte
	epoch    uint64
	created  time.Time

	fenced    bool
	ended     bool
	endReason string

	receivedThrough uint64
	receivedBytes   uint64
	consumedThrough uint64
	consumedBytes   uint64
	head            [32]byte
	assembly        *assembly
	queue           []Delivery
	creditQueued    bool

	ledger      []ledgerEntry
	lastReceipt uint64
	signed      []Receipt

	changed chan struct{}
}

func (in *InStream) notifyLocked() {
	close(in.changed)
	in.changed = make(chan struct{})
}

func (in *InStream) ID() [16]byte { return in.id }

func (in *InStream) Lane() string     { return in.lane.Name }
func (in *InStream) FromSeat() string { return in.from }
func (in *InStream) ToSeat() string   { return in.to }

func (in *InStream) ChainHead() [32]byte {
	in.session.mu.Lock()
	defer in.session.mu.Unlock()
	return in.head
}

func (in *InStream) Recv(ctx context.Context) (Delivery, error) {
	s := in.session
	s.mu.Lock()
	for {
		delivery, ok, err := in.takeLocked(true)
		if ok || err != nil {
			s.unlock()
			return delivery, err
		}
		changed := in.changed
		s.unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return Delivery{}, ctx.Err()
		}
		s.mu.Lock()
	}
}

func (in *InStream) TryRecv(frames bool) (Delivery, bool, error) {
	s := in.session
	s.mu.Lock()
	defer s.unlock()
	return in.takeLocked(frames)
}

func (in *InStream) takeLocked(frames bool) (Delivery, bool, error) {
	s := in.session
	if len(in.queue) == 0 {
		if in.ended {
			return Delivery{}, false, fmt.Errorf("%w: %s", ErrClosed, in.endReason)
		}
		return Delivery{}, false, nil
	}
	delivery := in.queue[0]
	if delivery.Lost == nil && !frames {
		return Delivery{}, false, nil
	}
	in.queue[0] = Delivery{}
	in.queue = in.queue[1:]
	if delivery.Lost != nil {
		in.consumedThrough = delivery.Lost.Seq[1]
	} else {
		in.consumedThrough = delivery.Header.Seq
		in.consumedBytes += uint64(len(delivery.Payload))
	}
	if !in.ended {
		s.queueCreditLocked(in)
	}
	return delivery, true, nil
}

func (in *InStream) Settled() bool {
	s := in.session
	s.mu.Lock()
	defer s.mu.Unlock()
	return (in.ended || in.lastReceipt >= in.receivedThrough) && s.eventsDeliveredLocked()
}

func (in *InStream) End(reason string) {
	s := in.session
	s.mu.Lock()
	defer s.unlock()
	s.closeInLocked(in, reason)
}

func (in *InStream) framesLimit() uint64 {
	if in.lane.Mode == ModeBytes {
		return MaxSeq
	}
	return in.consumedThrough + in.lane.WindowFrames
}

func (in *InStream) bytesLimit() uint64 { return in.consumedBytes + in.lane.WindowBytes }

func (in *InStream) credit() *Credit {
	return &Credit{
		Type: TypeCredit, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: hex.EncodeToString(in.id[:]),
		Frames: in.framesLimit(), Bytes: in.bytesLimit(), AckedThroughSeq: in.receivedThrough,
	}
}

func (in *InStream) endLocked(reason string) {
	if in.ended {
		return
	}
	in.ended = true
	in.endReason = reason
	in.assembly = nil
	delete(in.session.in, in.id)
	in.session.closedIn[in.id] = true

	next := in.receivedThrough + 1
	in.session.events = append(in.session.events, Event{Kind: EventClosed, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: in.id, Seq: [2]uint64{next, next}, Reason: reason})
	in.notifyLocked()
}

func (in *InStream) frameLocked(a *assembly) error {
	h := a.header
	if in.ended || in.fenced || h.Seq <= in.receivedThrough {
		return nil
	}
	if (h.Flags&FlagBytesMode != 0) != (in.lane.Mode == ModeBytes) {
		return fmt.Errorf("frame %d: the bytes-mode flag does not match the lane", h.Seq)
	}
	if h.Len > in.lane.FrameMaxBytes {
		return fmt.Errorf("frame %d: %d bytes above the lane's %d", h.Seq, h.Len, in.lane.FrameMaxBytes)
	}
	if h.Seq != in.receivedThrough+1 {
		return fmt.Errorf("frame %d after %d", h.Seq, in.receivedThrough)
	}
	if h.Seq > in.framesLimit() || in.receivedBytes+uint64(h.Len) > in.bytesLimit() {
		return fmt.Errorf("frame %d overruns the credit", h.Seq)
	}
	in.head = ChainStep(in.head, a.encoded, sha256.Sum256(a.payload))
	in.receivedThrough = h.Seq
	in.receivedBytes += uint64(h.Len)
	in.ledger = append(in.ledger, ledgerEntry{first: h.Seq, last: h.Seq, bytes: uint64(h.Len), units: uint64(h.Units), head: in.head})
	in.queue = append(in.queue, Delivery{Header: h, Payload: a.payload})
	in.session.queueCreditLocked(in)
	in.deliveredLocked()
	return nil
}

func (in *InStream) deliveredLocked() {
	in.session.events = append(in.session.events, Event{Kind: EventDelivery, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: in.id})
	in.notifyLocked()
}

func (in *InStream) lostLocked(lost *Lost) error {
	if in.ended || lost.Seq[1] <= in.receivedThrough {
		return nil
	}
	if lost.Seq[0] != in.receivedThrough+1 {
		return fmt.Errorf("lost %v after %d", lost.Seq, in.receivedThrough)
	}
	head, err := hex.DecodeString(lost.ChainHead)
	if err != nil {
		return err
	}
	copy(in.head[:], head)
	in.receivedThrough = lost.Seq[1]
	in.assembly = nil
	in.ledger = append(in.ledger, ledgerEntry{first: lost.Seq[0], last: lost.Seq[1], lost: true, head: in.head})
	in.queue = append(in.queue, Delivery{Lost: &LostRange{Seq: lost.Seq, Reason: lost.Reason}})
	in.session.events = append(in.session.events, Event{Kind: EventLost, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: in.id, Seq: lost.Seq, Reason: lost.Reason})
	in.session.queueCreditLocked(in)
	in.deliveredLocked()
	return nil
}

const maxSignedReceipts = 16

func (in *InStream) proposalLocked(receipt *Receipt) error {
	s := in.session
	if receipt.Seq[1] <= in.lastReceipt {
		for index := range in.signed {
			if in.signed[index].Seq == receipt.Seq {
				s.sendControlLocked(&in.signed[index])
			}
		}
		return nil
	}
	if receipt.Seq[0] != in.lastReceipt+1 || receipt.Seq[1] > in.receivedThrough {
		return fmt.Errorf("receipt %v: received through %d, receipted through %d", receipt.Seq, in.receivedThrough, in.lastReceipt)
	}
	frames, bytes, units, head, count, ok := tally(in.ledger, receipt.Seq[1])
	if !ok || frames != receipt.Frames || bytes != receipt.Bytes || units != receipt.Units || hex.EncodeToString(head[:]) != receipt.ChainHead {
		return fmt.Errorf("receipt %v does not match the frames received", receipt.Seq)
	}
	config := s.host.config
	key, found := config.Keys.SeatKey(in.from)
	if sender, _ := VerifyReceipt(config.RunID, *receipt, key, nil); !found || !sender {
		return fmt.Errorf("receipt %v: the sender's signature does not verify", receipt.Seq)
	}
	signature, err := config.Keys.Sign(in.to, ReceiptSigningText(config.RunID, *receipt))
	if err != nil {
		return err
	}
	signed := *receipt
	countersignature := base64.StdEncoding.EncodeToString(signature)
	signed.SigReceiver = &countersignature
	in.ledger = in.ledger[count:]
	in.lastReceipt = receipt.Seq[1]
	in.signed = append(in.signed, signed)
	if len(in.signed) > maxSignedReceipts {
		in.signed = in.signed[1:]
	}
	s.sendControlLocked(&signed)
	event := signed
	s.events = append(s.events, Event{Kind: EventReceipt, Lane: in.lane.Name, FromSeat: in.from, ToSeat: in.to, StreamID: in.id, Seq: signed.Seq, Receipt: &event})
	return nil
}
