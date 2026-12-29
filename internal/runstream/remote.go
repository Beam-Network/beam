package runstream

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"
)

type remoteIn struct {
	lanes      *Lanes
	stream     *InStream
	key        pairKey
	collective bool

	bytes bool
}

func (l *Lanes) Attach(peer, carrier string, conn io.ReadWriteCloser) error {
	if l.config.HostOf == nil {
		conn.Close()
		return errors.New("runstream: the lanes carry in-host pairs only (no HostOf)")
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		conn.Close()
		return ErrHostClosed
	}
	session, err := l.sessionLocked(peer, carrier)
	l.mu.Unlock()
	if err != nil {
		conn.Close()
		return err
	}
	if err := session.Attach(conn); err != nil {
		return err
	}
	l.mu.Lock()
	l.readyLocked()
	l.mu.Unlock()
	return nil
}

func (l *Lanes) sessionLocked(peer, carrier string) (*Session, error) {
	session, err := l.host.Session(SessionConfig{Peer: peer, Carrier: carrier})
	if err != nil {
		return nil, err
	}
	if !l.serving[session] {
		l.serving[session] = true
		go l.acceptStreams(session)
	}
	return session, nil
}

func (l *Lanes) acceptStreams(session *Session) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-l.done
		cancel()
	}()
	defer cancel()
	defer func() {
		l.mu.Lock()
		delete(l.serving, session)
		l.mu.Unlock()
	}()
	for {
		in, err := session.Accept(ctx)
		if err != nil {
			return
		}
		l.mu.Lock()
		reason := l.takeInLocked(session, in)
		l.mu.Unlock()
		if reason != "" {
			in.End(reason)
		}
	}
}

const hostWait = 30 * time.Second

type waitingIn struct {
	session *Session
	in      *InStream
}

type waitingEnd struct {
	in     *InStream
	reason string
}

func (l *Lanes) takeInLocked(session *Session, in *InStream) string {
	if l.closed {
		return CloseRunTerminal
	}
	host, found := l.config.HostOf(in.FromSeat())
	if !found {
		l.waitingIns[in.ID()] = waitingIn{session: session, in: in}
		time.AfterFunc(hostWait, func() { l.expireWaitingIn(in) })
		return ""
	}
	if host != session.Peer() {
		return CloseGrantRefused
	}
	seat := l.local[in.ToSeat()]
	if seat == nil {
		return CloseSeatLost
	}
	source := &remoteIn{lanes: l, stream: in, key: pairKey{in.Lane(), in.FromSeat(), in.ToSeat()}, collective: l.collectives[in.Lane()] != nil}
	source.bytes = !source.collective && l.lanes[in.Lane()] != nil && l.lanes[in.Lane()].Mode == ModeBytes
	l.ins[in.ID()] = source
	switch {
	case source.collective:
		l.collectiveIns[source.key] = source
		l.wakeCollectivesLocked()
	case source.bytes:
		go l.drainBytes(source)
	default:
		seat.enqueueLocked(source)
	}
	return ""
}

func (l *Lanes) takeWaitingInsLocked() []waitingEnd {
	var ending []waitingEnd
	for id, entry := range l.waitingIns {
		if _, found := l.config.HostOf(entry.in.FromSeat()); !found {
			continue
		}
		delete(l.waitingIns, id)
		if reason := l.takeInLocked(entry.session, entry.in); reason != "" {
			ending = append(ending, waitingEnd{in: entry.in, reason: reason})
		}
	}
	return ending
}

func (l *Lanes) expireWaitingIn(in *InStream) {
	l.mu.Lock()
	entry, waiting := l.waitingIns[in.ID()]
	if waiting && entry.in == in {
		delete(l.waitingIns, in.ID())
	}
	l.mu.Unlock()
	if waiting && entry.in == in {
		l.config.Logf("runstream: %s %s→%s: no seat_streams named the host of %s within %s", in.Lane(), in.FromSeat(), in.ToSeat(), in.FromSeat(), hostWait)
		in.End(CloseGrantRefused)
	}
}

func (l *Lanes) sessionEvent(event Event) {
	l.mu.Lock()
	switch event.Kind {
	case EventCredit:
		l.drainRemoteReplayLocked(pairKey{event.Lane, event.FromSeat, event.ToSeat})
		l.readyLocked()
	case EventDelivery:
		if source := l.ins[event.StreamID]; source != nil && !source.collective && !source.bytes {
			if seat := l.local[event.ToSeat]; seat != nil {
				seat.enqueueLocked(source)
			}
		}
	case EventLost:
		if event.Sender && l.lanes[event.Lane] != nil && l.lanes[event.Lane].Mode == ModeBytes {

			l.closeBytesLocked(bytesOfPair(pairKey{event.Lane, event.FromSeat, event.ToSeat}))
		} else if event.Sender && l.collectives[event.Lane] == nil {
			if seat := l.local[event.FromSeat]; seat != nil {
				seat.lostLocked(event.Lane, event.ToSeat, DirOut, event.Seq[0], event.Seq[1], event.Reason)
				if lane := l.lanes[event.Lane]; lane != nil && lane.Audited {
					seat.retention(lane).lostRange(event.StreamID, event.ToSeat, event.Seq)
				}
			}
		}
	case EventClosed:
		key := pairKey{event.Lane, event.FromSeat, event.ToSeat}
		if event.Sender {
			if out := l.outs[key]; out != nil && out.ID() == event.StreamID {
				delete(l.outs, key)
				l.loseRemoteReplayLocked(key, LostPeerLost)
			}
			l.closeBytesLocked(bytesOfPair(key))
		} else if source := l.ins[event.StreamID]; source != nil && !source.collective && !source.bytes {
			if seat := l.local[event.ToSeat]; seat != nil {

				seat.enqueueLocked(source)

				if reason := inboundLostReason(event.Reason); reason != "" {
					seat.lostLocked(event.Lane, event.FromSeat, DirIn, event.Seq[0], event.Seq[1], reason)
				}
			}
		}
	}
	if l.collectives[event.Lane] != nil {
		l.wakeCollectivesLocked()
	}
	l.mu.Unlock()
	l.events(event)
}

func inboundLostReason(reason string) string {
	switch reason {
	case CloseDone, CloseRunTerminal:
		return ""
	case LostResumeExpired, CloseEpochFenced:
		return reason
	default:
		return LostPeerLost
	}
}

func (l *Lanes) outLocked(lane *LaneSpec, from, to string) *OutStream {
	key := pairKey{lane.Name, from, to}
	if l.directory == nil || l.config.HostOf == nil || l.local[from] == nil {
		if out := l.outs[key]; out != nil && !out.Ended() {
			return out
		}
		return nil
	}
	carrier, found := l.host.pairCarrier(lane.Name, from, to, l.directory.Epoch)
	if out := l.outs[key]; out != nil {

		if !out.Ended() && (!found || out.session.Carrier() == carrier) {
			return out
		}
		delete(l.outs, key)
	}
	if !found || carrier == CarrierInHost {
		return nil
	}
	peer, found := l.config.HostOf(to)
	if !found {
		return nil
	}
	session, err := l.sessionLocked(peer, carrier)
	if err != nil {
		l.config.Logf("runstream: %s %s→%s: %v", lane.Name, from, to, err)
		return nil
	}
	out, err := session.Open(lane.Name, from, to)
	if err != nil {
		l.config.Logf("runstream: %s %s→%s: %v", lane.Name, from, to, err)
		return nil
	}
	l.outs[key] = out
	return out
}

func (l *Lanes) canSendRemoteLocked(lane *LaneSpec, from, to string, size int) bool {
	if len(l.replays[pairKey{lane.Name, from, to}]) > 0 {
		return false
	}
	out := l.outLocked(lane, from, to)
	return out != nil && out.CanSend(size)
}

func (l *Lanes) sendRemoteLocked(seat *localSeat, lane *LaneSpec, to string, frame *keptFrame) uint64 {
	if !l.canSendRemoteLocked(lane, seat.id, to, len(frame.payload)) {
		return 0
	}
	out := l.outs[pairKey{lane.Name, seat.id, to}]
	sent, err := out.TrySend(l.wireFrame(frame))
	if err != nil {
		if !errors.Is(err, ErrNoCredit) {
			l.config.Logf("runstream: %s %s→%s: %v", lane.Name, seat.id, to, err)
		}
		return 0
	}
	if lane.Retain != nil {
		seat.retention(lane).sent(frame, to, out.ID(), sent, true, l.host.config.Now())
	}
	return sent.Seq
}

func (l *Lanes) wireFrame(frame *keptFrame) Frame {
	causes := make([]Cause, 0, len(frame.causes))
	for _, cause := range frame.causes {
		causes = append(causes, Cause{LaneIdx: l.laneIndex[cause.Lane], Seq: cause.Seq})
	}
	return Frame{Key: frame.key, Payload: frame.payload, Causes: causes, Commit: frame.commit, Units: frame.units}
}

func (l *Lanes) replayRemoteLocked(lane *LaneSpec, from, to string, frames []*keptFrame) {
	key := pairKey{lane.Name, from, to}
	if l.outLocked(lane, from, to) == nil {
		for _, frame := range frames {
			if seat := l.local[from]; seat != nil {
				seat.lostLocked(lane.Name, frame.to, DirOut, frame.seq, frame.seq, LostPeerLost)
			}
		}
		return
	}
	l.replays[key] = append(l.replays[key], frames...)
	l.drainRemoteReplayLocked(key)
}

func (l *Lanes) drainRemoteReplayLocked(key pairKey) {
	queue := l.replays[key]
	out := l.outs[key]
	lane, seat := l.lanes[key.lane], l.local[key.from]
	for len(queue) > 0 && out != nil {
		sent, err := out.TrySend(l.wireFrame(queue[0]))
		if err != nil {
			if errors.Is(err, ErrNoCredit) {
				break
			}
			l.loseRemoteReplayLocked(key, LostPeerLost)
			return
		}
		if lane != nil && lane.Retain != nil && seat != nil {

			seat.retention(lane).sent(queue[0], key.to, out.ID(), sent, false, l.host.config.Now())
		}
		queue = queue[1:]
	}
	if len(queue) == 0 {
		delete(l.replays, key)
		return
	}
	l.replays[key] = queue
}

func (l *Lanes) loseRemoteReplayLocked(key pairKey, reason string) {
	seat := l.local[key.from]
	for _, frame := range l.replays[key] {
		if seat != nil {
			seat.lostLocked(key.lane, frame.to, DirOut, frame.seq, frame.seq, reason)
		}
	}
	delete(l.replays, key)
}

func (l *Lanes) endRemoteLocked(match func(pairKey) bool, reason string) {
	for key, out := range l.outs {
		if match(key) {
			delete(l.outs, key)
			l.loseRemoteReplayLocked(key, LostPeerLost)
			out.End(reason)
		}
	}
	for id, source := range l.ins {
		if match(source.key) {
			delete(l.ins, id)
			if l.collectiveIns[source.key] == source {
				delete(l.collectiveIns, source.key)
			}
			source.stream.End(reason)
		}
	}
	l.closeBytesLocked(func(c *bytesConn) bool {
		return match(pairKey{c.key.lane, c.key.local, c.key.peer}) || match(pairKey{c.key.lane, c.key.peer, c.key.local})
	})
	l.collectiveCond.Broadcast()
}

func (r *remoteIn) pushLocked(seat *localSeat) (pushed, keep bool) {
	delivery, ok, err := r.stream.TryRecv(seat.credits > 0)
	if err != nil {
		if r.lanes.ins[r.stream.ID()] == r {
			delete(r.lanes.ins, r.stream.ID())
		}
		return false, false
	}
	if !ok {

		return false, seat.credits == 0
	}
	lane := r.key.lane
	if delivery.Lost != nil {
		seat.lostLocked(lane, r.key.from, DirIn, delivery.Lost.Seq[0], delivery.Lost.Seq[1], delivery.Lost.Reason)
		return true, true
	}
	seat.credits--
	header := delivery.Header
	message := &SocketFrame{Type: SocketFrameType, Lane: lane, From: r.key.from, Seq: header.Seq, Key: FormatRoutingKey(header.Key),
		Cause: make([]SocketCause, 0, len(header.Causes)), Units: header.Units}
	for _, cause := range header.Causes {
		message.Cause = append(message.Cause, SocketCause{Lane: r.lanes.laneNames[cause.LaneIdx], Seq: cause.Seq})
	}
	if len(header.Commit) > 0 {
		commit := base64.StdEncoding.EncodeToString(header.Commit)
		message.Commit = &commit
	}
	seat.sendLocked(message, delivery.Payload, -1)
	seat.routes(lane).from.set(header.Key, r.key.from)
	return true, true
}

func (l *Lanes) Settle(ctx context.Context, seatID string) error {
	for {
		l.mu.Lock()
		var waiting []interface{ Settled() bool }
		for key, out := range l.outs {
			if key.from == seatID {
				waiting = append(waiting, out)
			}
		}
		for _, source := range l.ins {
			if source.key.to == seatID {
				waiting = append(waiting, source.stream)
			}
		}
		l.mu.Unlock()
		settled := true
		for _, stream := range waiting {
			if !stream.Settled() {
				settled = false
				break
			}
		}
		if settled {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("runstream: the pairs of %s are not receipted: %w", seatID, ctx.Err())
		case <-l.done:
			return ErrHostClosed
		case <-time.After(5 * time.Millisecond):
		}
	}
}
