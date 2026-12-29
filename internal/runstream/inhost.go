package runstream

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"time"
)

type inPair struct {
	lanes    *Lanes
	lane     *LaneSpec
	from, to string
	id       [16]byte

	reverse bool

	nextSeq       uint64
	head          [32]byte
	consumed      uint64
	consumedBytes uint64
	sentBytes     uint64
	queue         []*delivery
	replay        []*keptFrame
	ledger        []ledgerEntry
	lastReceipt   uint64
	lastReceiptAt time.Time
	closed        bool

	conns []io.Closer
}

type delivery struct {
	seq     uint64
	key     uint64
	causes  []SocketCause
	commit  []byte
	units   uint32
	payload []byte
}

type keptFrame struct {
	to      string
	stream  [16]byte
	seq     uint64
	key     uint64
	causes  []SocketCause
	commit  []byte
	units   uint32
	payload []byte
	at      time.Time
}

func (p *inPair) window() (frames, bytes uint64) {
	return p.lane.WindowFrames, p.lane.WindowBytes
}

func (p *inPair) freeFrames() uint64 {
	if p.closed {
		return 0
	}
	frames, _ := p.window()
	inFlight := p.nextSeq - 1 - p.consumed
	if inFlight >= frames {
		return 0
	}
	return frames - inFlight
}

func (p *inPair) canSend(size int) bool {
	if p.closed || len(p.replay) > 0 {
		return false
	}
	frames, bytes := p.window()
	if p.lane.Mode == ModeFrames && p.nextSeq > p.consumed+frames {
		return false
	}
	return p.sentBytes+uint64(size) <= p.consumedBytes+bytes
}

func (l *Lanes) pairForLocked(lane *LaneSpec, from, to string) *inPair {
	return l.pairs[pairKey{lane.Name, from, to}]
}

func (l *Lanes) openPairLocked(lane *LaneSpec, from, to string) *inPair {
	if pair := l.pairForLocked(lane, from, to); pair != nil {
		if pair.reverse || l.grantedLocked(lane, from, to) {
			return pair
		}
		return nil
	}
	if l.local[from] == nil || l.local[to] == nil || !l.grantedLocked(lane, from, to) {
		return nil
	}
	return l.newPairLocked(lane, from, to, false)
}

func (l *Lanes) grantedLocked(lane *LaneSpec, from, to string) bool {
	if l.directory == nil {
		return false
	}
	for _, carrier := range l.config.InHostCarriers {
		if _, found := l.host.grant(lane.Name, from, to, l.directory.Epoch, carrier); found {
			return true
		}
	}
	return false
}

func (l *Lanes) newPairLocked(lane *LaneSpec, from, to string, reverse bool) *inPair {
	var id [16]byte
	_, _ = rand.Read(id[:])
	now := l.host.config.Now()
	pair := &inPair{lanes: l, lane: lane, from: from, to: to, id: id, reverse: reverse, nextSeq: 1,
		head: ChainGenesis(l.host.config.RunID, lane.Name, from, to, id), lastReceiptAt: now}
	l.pairs[pairKey{lane.Name, from, to}] = pair
	return pair
}

func (l *Lanes) acceptLocked(pair *inPair, frame *keptFrame, retain, last bool) (uint64, error) {
	header := FrameHeader{Seq: pair.nextSeq, Key: frame.key, Len: uint32(len(frame.payload)), Commit: frame.commit, Units: frame.units}
	if last {
		header.Flags |= FlagLast
	}
	if pair.lane.Mode == ModeBytes {
		header.Flags |= FlagBytesMode
	}
	for _, cause := range frame.causes {
		header.Causes = append(header.Causes, Cause{LaneIdx: l.laneIndex[cause.Lane], Seq: cause.Seq})
	}
	encoded, err := AppendHeader(nil, header)
	if err != nil {
		return 0, err
	}
	pair.nextSeq++
	sent := Sent{Seq: header.Seq, Header: encoded, PayloadSHA256: sha256.Sum256(frame.payload), PrevHead: pair.head}
	pair.head = ChainStep(pair.head, encoded, sent.PayloadSHA256)
	pair.sentBytes += uint64(len(frame.payload))
	pair.ledger = append(pair.ledger, ledgerEntry{first: header.Seq, last: header.Seq, bytes: uint64(len(frame.payload)), units: uint64(frame.units), head: pair.head})
	if pair.lane.Mode == ModeFrames {
		pair.queue = append(pair.queue, &delivery{seq: header.Seq, key: frame.key, causes: frame.causes, commit: frame.commit, units: frame.units, payload: frame.payload})
		if pair.lane.collective {

			l.collectiveCond.Broadcast()
		} else if receiver := l.local[pair.to]; receiver != nil {
			receiver.enqueueLocked(pair)
		}
	}
	if pair.lane.Retain != nil {
		if sender := l.local[pair.from]; sender != nil {
			sender.retention(pair.lane).sent(frame, pair.to, pair.id, sent, retain, l.host.config.Now())
		}
	}
	if header.Seq-pair.lastReceipt >= pair.lane.ReceiptEveryFrames {
		pair.receiptLocked(l.host.config.Now())
	}
	return header.Seq, nil
}

func (p *inPair) pushLocked(seat *localSeat) (pushed, keep bool) {
	if len(p.queue) == 0 {
		return false, false
	}
	if seat.credits == 0 {
		return false, true
	}
	frame := p.queue[0]
	p.queue[0] = nil
	p.queue = p.queue[1:]
	seat.credits--
	message := &SocketFrame{Type: SocketFrameType, Lane: p.lane.Name, From: p.from, Seq: frame.seq, Key: FormatRoutingKey(frame.key),
		Cause: frame.causes, Units: frame.units}
	if message.Cause == nil {
		message.Cause = []SocketCause{}
	}
	if len(frame.commit) > 0 {
		commit := base64.StdEncoding.EncodeToString(frame.commit)
		message.Commit = &commit
	}
	seat.sendLocked(message, frame.payload, -1)
	seat.routes(p.lane.Name).from.set(frame.key, p.from)
	p.lanes.consumedLocked(p, frame.seq, len(frame.payload))
	return true, len(p.queue) > 0
}

func (l *Lanes) consumedLocked(pair *inPair, seq uint64, size int) {
	pair.consumed = seq
	pair.consumedBytes += uint64(size)
	if pair.lane.collective {
		l.wakeCollectivesLocked()
		return
	}
	l.drainReplayLocked(pair)
	l.readyPairLocked(pair)
}

func (l *Lanes) readyPairLocked(pair *inPair) {
	sender := l.local[pair.from]
	if sender == nil {
		return
	}
	key := waitKey{pair.lane.Name, pair.to}
	if sender.waitingPeer[key] && pair.canSend(0) {
		delete(sender.waitingPeer, key)
		to := pair.to
		sender.sendLocked(&SocketReady{Type: SocketReadyType, Lane: pair.lane.Name, To: &to}, nil, -1)
	}
}

func (l *Lanes) drainReplayLocked(pair *inPair) {
	for len(pair.replay) > 0 && !pair.closed {
		frame := pair.replay[0]
		frames, bytes := pair.window()
		if pair.nextSeq > pair.consumed+frames || pair.sentBytes+uint64(len(frame.payload)) > pair.consumedBytes+bytes {
			return
		}
		pair.replay = pair.replay[1:]
		if _, err := l.acceptLocked(pair, frame, false, false); err != nil {
			l.config.Logf("runstream: replay on %s %s→%s: %v", pair.lane.Name, pair.from, pair.to, err)
		}
	}
}

func (p *inPair) receiptLocked(now time.Time) {
	through := p.nextSeq - 1
	p.lastReceiptAt = now
	if through <= p.lastReceipt {
		return
	}
	frames, bytes, units, head, count, ok := tally(p.ledger, through)
	if !ok {
		return
	}
	config := p.lanes.host.config
	receipt := Receipt{
		Type: TypeReceipt, Lane: p.lane.Name, FromSeat: p.from, ToSeat: p.to, StreamID: hex.EncodeToString(p.id[:]),
		Seq: [2]uint64{p.lastReceipt + 1, through}, Period: ReceiptPeriod(now), Frames: frames, Bytes: bytes, Units: units, ChainHead: hex.EncodeToString(head[:]),
	}
	text := ReceiptSigningText(config.RunID, receipt)
	sender, err := config.Keys.Sign(p.from, text)
	if err != nil {
		p.lanes.config.Logf("runstream: receipt of %s %s→%s: %v", p.lane.Name, p.from, p.to, err)
		return
	}
	receiver, err := config.Keys.Sign(p.to, text)
	if err != nil {
		p.lanes.config.Logf("runstream: receipt of %s %s→%s: %v", p.lane.Name, p.from, p.to, err)
		return
	}
	receipt.SigSender = base64.StdEncoding.EncodeToString(sender)
	countersignature := base64.StdEncoding.EncodeToString(receiver)
	receipt.SigReceiver = &countersignature
	p.ledger = p.ledger[count:]
	p.lastReceipt = through
	forSender, forReceiver := receipt, receipt
	p.lanes.emit(Event{Kind: EventReceipt, Sender: true, Lane: p.lane.Name, FromSeat: p.from, ToSeat: p.to, StreamID: p.id, Seq: receipt.Seq, Receipt: &forSender})
	p.lanes.emit(Event{Kind: EventReceipt, Lane: p.lane.Name, FromSeat: p.from, ToSeat: p.to, StreamID: p.id, Seq: receipt.Seq, Receipt: &forReceiver})
}

func (l *Lanes) closePairLocked(pair *inPair, reason string) {
	if pair.closed {
		return
	}
	pair.receiptLocked(l.host.config.Now())
	pair.closed = true
	if len(pair.replay) > 0 {
		lostReason := LostEpochFenced
		if reason != CloseEpochFenced {
			lostReason = LostPeerLost
		}
		if sender := l.local[pair.from]; sender != nil {
			for _, frame := range pair.replay {
				sender.lostLocked(pair.lane.Name, frame.to, DirOut, frame.seq, frame.seq, lostReason)
			}
		}
		pair.replay = nil
	}
	if l.lost[pair.to] {
		pair.queue = nil
	}
	for _, conn := range pair.conns {
		_ = conn.Close()
	}
	pair.conns = nil
	delete(l.pairs, pairKey{pair.lane.Name, pair.from, pair.to})
	if pair.lane.collective {
		l.collectiveCond.Broadcast()
	}
	l.emit(Event{Kind: EventClosed, Sender: true, Lane: pair.lane.Name, FromSeat: pair.from, ToSeat: pair.to, StreamID: pair.id, Reason: reason})
	l.emit(Event{Kind: EventClosed, Lane: pair.lane.Name, FromSeat: pair.from, ToSeat: pair.to, StreamID: pair.id, Reason: reason})
}

type retention struct {
	spec    *Retention
	perPeer map[string][]*keptFrame
	bytes   map[string]uint64
	byKey   map[uint64][]*keptFrame
	evicted map[uint64]map[string][2]uint64
	order   []uint64

	streams map[[16]byte]*auditStream
}

func newRetention(spec *Retention, audited bool) *retention {
	r := &retention{spec: spec, perPeer: map[string][]*keptFrame{}, bytes: map[string]uint64{}, byKey: map[uint64][]*keptFrame{},
		evicted: map[uint64]map[string][2]uint64{}}
	if audited {
		r.streams = map[[16]byte]*auditStream{}
	}
	return r
}

func (r *retention) sent(frame *keptFrame, to string, stream [16]byte, sent Sent, keep bool, now time.Time) {
	if r.streams != nil {
		r.chain(stream, to, sent, keep)
	}
	if keep {
		frame.to, frame.stream, frame.seq, frame.at = to, stream, sent.Seq, now
		r.add(frame)
	}
}

func (r *retention) add(frame *keptFrame) {
	r.perPeer[frame.to] = append(r.perPeer[frame.to], frame)
	r.bytes[frame.to] += uint64(len(frame.payload))
	if r.spec.ByKey {
		r.byKey[frame.key] = append(r.byKey[frame.key], frame)
	}
	for len(r.perPeer[frame.to]) > r.spec.Frames || r.bytes[frame.to] > r.spec.MaxBytes {
		r.evict(frame.to, true)
	}
}

func (r *retention) evict(peer string, noted bool) {
	frames := r.perPeer[peer]
	if len(frames) == 0 {
		return
	}
	oldest := frames[0]
	r.perPeer[peer] = frames[1:]
	if len(r.perPeer[peer]) == 0 {
		delete(r.perPeer, peer)
	}
	r.bytes[peer] -= uint64(len(oldest.payload))
	if r.bytes[peer] == 0 {
		delete(r.bytes, peer)
	}
	r.forgetChain(oldest, true)
	if !r.spec.ByKey {
		return
	}
	keyed := r.byKey[oldest.key]
	for index, frame := range keyed {
		if frame == oldest {
			keyed = append(keyed[:index], keyed[index+1:]...)
			break
		}
	}
	if len(keyed) == 0 {
		delete(r.byKey, oldest.key)
	} else {
		r.byKey[oldest.key] = keyed
	}
	if !noted {
		return
	}
	ranges := r.evicted[oldest.key]
	if ranges == nil {
		ranges = map[string][2]uint64{}
		r.evicted[oldest.key] = ranges
		r.order = append(r.order, oldest.key)
		for len(r.order) > maxRouteKeys {
			delete(r.evicted, r.order[0])
			r.order = r.order[1:]
		}
	}
	span, found := ranges[oldest.to]
	if !found {
		span = [2]uint64{oldest.seq, oldest.seq}
	}
	span[0], span[1] = min(span[0], oldest.seq), max(span[1], oldest.seq)
	ranges[oldest.to] = span
}

func (r *retention) expire(now time.Time) {
	for peer, frames := range r.perPeer {
		for len(frames) > 0 && now.Sub(frames[0].at) > r.spec.Seconds {
			r.evict(peer, true)
			frames = r.perPeer[peer]
		}
	}
}

func (r *retention) release(key uint64) {
	for _, frame := range r.byKey[key] {
		frames := r.perPeer[frame.to]
		for index, candidate := range frames {
			if candidate == frame {
				r.perPeer[frame.to] = append(frames[:index], frames[index+1:]...)
				r.bytes[frame.to] -= uint64(len(frame.payload))
				r.forgetChain(frame, false)
				break
			}
		}
		if len(r.perPeer[frame.to]) == 0 {
			delete(r.perPeer, frame.to)
			delete(r.bytes, frame.to)
		}
	}
	delete(r.byKey, key)
	r.forget(key)
}

func (r *retention) forget(key uint64) {
	if _, found := r.evicted[key]; !found {
		return
	}
	delete(r.evicted, key)
	for index, candidate := range r.order {
		if candidate == key {
			r.order = append(r.order[:index], r.order[index+1:]...)
			break
		}
	}
}

func (l *Lanes) replayLocked(seat *localSeat, lane *LaneSpec, key uint64, to string) {
	retained := seat.retention(lane)
	for peer, span := range retained.evicted[key] {
		seat.lostLocked(lane.Name, peer, DirOut, span[0], span[1], LostResumeExpired)
	}
	retained.forget(key)
	frames := retained.byKey[key]
	if len(frames) == 0 {
		return
	}
	if l.local[to] == nil {
		l.replayRemoteLocked(lane, seat.id, to, frames)
		return
	}
	pair := l.openPairLocked(lane, seat.id, to)
	if pair == nil {

		for _, frame := range frames {
			seat.lostLocked(lane.Name, frame.to, DirOut, frame.seq, frame.seq, LostPeerLost)
		}
		return
	}
	pair.replay = append(pair.replay, frames...)
	l.drainReplayLocked(pair)
}
