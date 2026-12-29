package runstream

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
)

type localSeat struct {
	owner      *Lanes
	id         string
	workspace  string
	socketPath string
	listener   *net.UnixListener
	conn       *seatConn
	credits    uint64

	inbound     []inbound
	lanes       map[string]*laneRoutes
	retained    map[string]*retention
	waitingLane map[string]bool
	waitingPeer map[waitKey]bool
	stagedEpoch uint64
	stagedPath  string
	stopped     bool

	laneless bool

	handoffs     map[string]*handoff
	handoffOrder []string

	collectives map[string]*seatCollective
}

type waitKey struct {
	lane, to string
}

type laneRoutes struct {
	bound, last, from *keyTable
}

func (s *localSeat) routes(lane string) *laneRoutes {
	routes := s.lanes[lane]
	if routes == nil {
		routes = &laneRoutes{bound: newKeyTable(maxRouteKeys), last: newKeyTable(maxRouteKeys), from: newKeyTable(maxRouteKeys)}
		s.lanes[lane] = routes
	}
	return routes
}

func (s *localSeat) retention(lane *LaneSpec) *retention {
	retained := s.retained[lane.Name]
	if retained == nil {
		retained = newRetention(lane.Retain, lane.Audited)
		s.retained[lane.Name] = retained
	}
	return retained
}

func (s *localSeat) sendLocked(message any, payload []byte, fd int) {
	record, err := EncodeHostMessage(message, payload)
	if err != nil {
		s.owner.config.Logf("runstream: seat %s: a host message is refused: %v", s.id, err)
		closeDescriptor(fd)
		return
	}
	if s.conn == nil {
		closeDescriptor(fd)
		return
	}
	s.conn.queue(record, fd)
}

func (s *localSeat) lostLocked(lane, peer, dir string, first, last uint64, reason string) {
	s.sendLocked(&SocketLost{Type: SocketLostType, Lane: lane, Peer: peer, Dir: dir, Seq: [2]uint64{first, last}, Reason: reason}, nil, -1)
}

func (s *localSeat) routeMovedLocked(lane string, key uint64, from, to, reason string) {
	moved := &SocketRouteMoved{Type: SocketRouteMovedType, Lane: lane, Key: FormatRoutingKey(key), From: from, Reason: reason}
	if to != "" {
		moved.To = &to
	}
	s.sendLocked(moved, nil, -1)
}

type inbound interface {
	pushLocked(seat *localSeat) (pushed, keep bool)
}

func (s *localSeat) enqueueLocked(source inbound) {
	if !slices.Contains(s.inbound, source) {
		s.inbound = append(s.inbound, source)
	}
	s.pumpLocked()
}

func (s *localSeat) pumpLocked() {
	for s.conn != nil && len(s.inbound) > 0 {
		progressed := false
		for count := len(s.inbound); count > 0 && s.conn != nil; count-- {
			source := s.inbound[0]
			s.inbound = s.inbound[1:]
			pushed, keep := source.pushLocked(s)
			if keep {
				s.inbound = append(s.inbound, source)
			}
			progressed = progressed || pushed
		}
		if !progressed {
			return
		}
	}
}

func (s *localSeat) stop() {
	s.owner.mu.Lock()
	s.stopped = true
	s.endHandoffsLocked()
	listener, conn := s.listener, s.conn
	s.listener, s.conn = nil, nil
	s.owner.mu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	if conn != nil {
		conn.close()
	}
	if s.socketPath != "" {
		_ = os.Remove(s.socketPath)
	}
}

func (l *Lanes) AttachSeat(seatID, workspace string) (string, error) {
	return l.attachSeat(seatID, workspace, false)
}

func (l *Lanes) AttachAuditSeat(seatID, workspace string) (string, error) {
	return l.attachSeat(seatID, workspace, true)
}

func (l *Lanes) attachSeat(seatID, workspace string, laneless bool) (string, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return "", ErrHostClosed
	}
	if l.local[seatID] != nil {
		l.mu.Unlock()
		return "", fmt.Errorf("runstream: seat %s is attached", seatID)
	}
	seat := &localSeat{owner: l, id: seatID, workspace: workspace, lanes: map[string]*laneRoutes{}, retained: map[string]*retention{},
		waitingLane: map[string]bool{}, waitingPeer: map[waitKey]bool{}, laneless: laneless}
	l.local[seatID] = seat
	l.mu.Unlock()
	l.host.AddSeat(seatID)
	socketPath := filepath.Join(workspace, filepath.FromSlash(SocketPath))
	listener, err := listenUnix(socketPath)
	if err != nil {
		l.mu.Lock()
		delete(l.local, seatID)
		l.mu.Unlock()
		return "", fmt.Errorf("runstream: serve the seat socket of %s: %w", seatID, err)
	}
	if l.config.SocketOwner != nil {
		if err := l.config.SocketOwner(seatID, socketPath); err != nil {
			_ = listener.Close()
			_ = os.Remove(socketPath)
			l.mu.Lock()
			delete(l.local, seatID)
			l.mu.Unlock()
			return "", err
		}
	}
	l.mu.Lock()
	seat.listener, seat.socketPath = listener, socketPath
	l.mu.Unlock()
	go l.acceptLoop(seat, listener)
	return socketPath, nil
}

func (l *Lanes) DetachSeat(seatID string) {
	l.mu.Lock()
	seat := l.local[seatID]
	if seat == nil {
		l.mu.Unlock()
		return
	}
	seat.stopCollectivesLocked()
	for key, pair := range l.pairs {
		if key.from == seatID || key.to == seatID {
			l.closePairLocked(pair, CloseSeatLost)
		}
	}
	l.endRemoteLocked(func(key pairKey) bool { return key.from == seatID || key.to == seatID }, CloseSeatLost)
	delete(l.local, seatID)
	l.mu.Unlock()
	seat.stop()
}

func listenUnix(socketPath string) (*net.UnixListener, error) {
	folder := filepath.Dir(socketPath)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(socketPath)
	address := socketPath
	if len(socketPath) > maxSocketPath {
		var name [12]byte
		if _, err := rand.Read(name[:]); err != nil {
			return nil, err
		}
		link := filepath.Join(shortTemp(), "bs-"+hex.EncodeToString(name[:]))
		if err := os.Symlink(folder, link); err != nil {
			return nil, err
		}
		defer os.Remove(link)
		address = filepath.Join(link, filepath.Base(socketPath))
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(socketPath, 0o666); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

const maxSocketPath = 100

func shortTemp() string {
	if temp := os.TempDir(); len(temp) <= 40 {
		return temp
	}
	return "/tmp"
}

func (l *Lanes) acceptLoop(seat *localSeat, listener *net.UnixListener) {
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		l.mu.Lock()
		if seat.stopped || seat.conn != nil {

			l.mu.Unlock()
			_ = conn.Close()
			continue
		}
		connection := newSeatConn(conn)
		seat.conn = connection
		seat.credits = 0
		if seat.stagedPath != "" {
			seat.sendLocked(&SocketDirectory{Type: SocketDirectoryType, Epoch: seat.stagedEpoch, Path: seat.stagedPath}, nil, -1)
		}
		seat.resendHandoffsLocked()
		seat.resendCombinesLocked()
		l.readyLocked()
		l.mu.Unlock()
		go connection.writeLoop()
		go l.readLoop(seat, connection)
	}
}

func (l *Lanes) readLoop(seat *localSeat, conn *seatConn) {
	reader := bufio.NewReaderSize(conn.conn, 64<<10)
	var breach error
	for {

		if _, err := reader.Peek(1); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, syscall.ECONNRESET) {
				breach = err
			}
			break
		}
		header, payload, err := ReadSocketRecord(reader, SocketMaxPayloadBytes)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				breach = err
			}
			break
		}
		messageType, message, issues := DecodeSocketHeader(header, SocketFromProgram)
		if len(issues) > 0 {
			breach = fmt.Errorf("%w: %v", ErrSocketRecord, issues)
			break
		}
		if len(payload) > 0 && !slices.Contains(SocketPayloadTypes, messageType) {
			breach = fmt.Errorf("%w: a %s record carries no payload", ErrSocketRecord, messageType)
			break
		}
		l.mu.Lock()
		if seat.conn != conn {
			l.mu.Unlock()
			return
		}
		err = l.handleLocked(seat, message, payload)
		l.mu.Unlock()
		if err != nil {
			breach = err
			break
		}
	}
	l.mu.Lock()
	if seat.conn == conn {
		seat.conn = nil
		seat.credits = 0
	}
	l.mu.Unlock()
	conn.close()
	if breach != nil {
		l.config.ProtocolError(seat.id, breach)
	}
}

func breach(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrSocketBreach, fmt.Sprintf(format, args...))
}

func (l *Lanes) handleLocked(seat *localSeat, message any, payload []byte) error {
	if seat.laneless {
		switch message.(type) {
		case *SocketAuditDone, *SocketRead:
		default:
			return breach("seat %s is an auditor in no lane: %T is not one of its messages", seat.id, message)
		}
	}
	switch message := message.(type) {
	case *SocketSend:
		return l.sendLocked(seat, message, payload)
	case *SocketRead:
		seat.credits = min(seat.credits+uint64(message.Frames), 1<<40)
		seat.pumpLocked()
		return nil
	case *SocketRoute:
		lane, err := l.senderLaneLocked(seat, message.Lane)
		if err != nil {
			return err
		}
		key, err := ParseRoutingKey(message.Key)
		if err != nil {
			return breach("%v", err)
		}
		routed := &SocketRouted{Type: SocketRoutedType, Lane: lane.Name, Key: message.Key}
		if peer := l.routeLocked(seat, lane, key); peer != "" {
			routed.To = &peer
		}
		seat.sendLocked(routed, nil, -1)
		return nil
	case *SocketBind:
		lane, err := l.senderLaneLocked(seat, message.Lane)
		if err != nil {
			return err
		}
		if lane.Choose.Kind != ChooseProgram {
			return breach("bind on lane %s, whose chooser is %s", lane.Name, lane.Choose.Kind)
		}
		if err := l.checkPeerLocked(seat, lane, message.To); err != nil {
			return err
		}
		key, err := ParseRoutingKey(message.Key)
		if err != nil {
			return breach("%v", err)
		}
		seat.routes(lane.Name).bound.set(key, message.To)
		return nil
	case *SocketReplay:
		lane, err := l.senderLaneLocked(seat, message.Lane)
		if err != nil {
			return err
		}
		if lane.Retain == nil || !lane.Retain.ByKey {
			return breach("replay on lane %s, which does not retain by key", lane.Name)
		}
		if err := l.checkPeerLocked(seat, lane, message.To); err != nil {
			return err
		}
		key, err := ParseRoutingKey(message.Key)
		if err != nil {
			return breach("%v", err)
		}
		seat.routes(lane.Name).bound.set(key, message.To)
		l.replayLocked(seat, lane, key, message.To)
		return nil
	case *SocketRelease:
		lane, err := l.senderLaneLocked(seat, message.Lane)
		if err != nil {
			return err
		}
		key, err := ParseRoutingKey(message.Key)
		if err != nil {
			return breach("%v", err)
		}
		if lane.Retain != nil && lane.Retain.ByKey {
			seat.retention(lane).release(key)
		}
		return nil
	case *SocketCollective:
		return l.collectiveCallLocked(seat, message)
	case *SocketConnect:
		return l.connectLocked(seat, message)
	case *SocketExportDone:
		return seat.answerLocked(message.RequestID, SocketExportRequestType, message.Path, "")
	case *SocketImportDone:
		return seat.answerLocked(message.RequestID, SocketImportRequestType, "", "")
	case *SocketCombineDone:
		return l.combineDoneLocked(seat, message)
	case *SocketAuditDone:
		return seat.answerLocked(message.Audit, SocketAuditRequestType, message.Path, message.Verdict)
	}
	return breach("%T is not a program message", message)
}

func (l *Lanes) senderLaneLocked(seat *localSeat, name string) (*LaneSpec, error) {
	lane := l.lanes[name]
	if lane == nil {
		return nil, breach("lane %s is not a lane of the plan", name)
	}
	if entry := l.seats[seat.id]; entry != nil && entry.Role != lane.From {
		return nil, breach("seat %s (role %s) has no sending end of lane %s", seat.id, entry.Role, name)
	}
	return lane, nil
}

func (l *Lanes) checkPeerLocked(seat *localSeat, lane *LaneSpec, to string) error {
	if l.directory == nil || !slices.Contains(l.peers[lane.Name][seat.id], to) {
		return breach("%s is not a peer of %s on lane %s", to, seat.id, lane.Name)
	}
	return nil
}

func (l *Lanes) sendLocked(seat *localSeat, message *SocketSend, payload []byte) error {
	lane, err := l.senderLaneLocked(seat, message.Lane)
	if err != nil {
		return err
	}
	if lane.Mode != ModeFrames {
		return breach("send on lane %s, a bytes-mode lane (connect)", lane.Name)
	}
	if uint64(len(payload)) > uint64(lane.FrameMaxBytes) {
		return breach("a frame of %d bytes on lane %s (at most %d)", len(payload), lane.Name, lane.FrameMaxBytes)
	}
	key, err := ParseRoutingKey(message.Key)
	if err != nil {
		return breach("%v", err)
	}
	if len(message.Cause) > MaxCauses {
		return breach("%d causes: run-stream/v1 carries at most %d", len(message.Cause), MaxCauses)
	}
	for _, cause := range message.Cause {
		if _, found := l.laneIndex[cause.Lane]; !found {
			return breach("a cause on lane %s, not a lane of the plan", cause.Lane)
		}
	}
	var commit []byte
	if message.Commit != nil {
		if commit, err = base64.StdEncoding.DecodeString(*message.Commit); err != nil || len(commit) > MaxCommitBytes {
			return breach("commit bytes")
		}
	}
	var units uint32
	if message.Units != nil {
		units = *message.Units
	}
	peer := ""
	if message.To != nil {
		if lane.Choose.Kind != ChooseProgram {
			return breach("send names to on lane %s, whose chooser is %s", lane.Name, lane.Choose.Kind)
		}
		if err := l.checkPeerLocked(seat, lane, *message.To); err != nil {
			return err
		}
		if l.inPairSetLocked(lane.Name, seat.id, *message.To) {
			peer = *message.To
		}
	} else {
		peer = l.routeLocked(seat, lane, key)
	}
	if peer == "" {
		if message.To != nil {
			return l.blockedLocked(seat, lane.Name, *message.To)
		}
		seat.waitingLane[lane.Name] = true
		seat.sendLocked(&SocketBlocked{Type: SocketBlockedType, Lane: lane.Name}, nil, -1)
		return nil
	}
	frame := &keptFrame{key: key, causes: message.Cause, commit: commit, units: units, payload: payload}
	var seq uint64
	if l.local[peer] == nil {

		if seq = l.sendRemoteLocked(seat, lane, peer, frame); seq == 0 {
			return l.blockedLocked(seat, lane.Name, peer)
		}
	} else {
		pair := l.openPairLocked(lane, seat.id, peer)
		if pair == nil || !pair.canSend(len(payload)) {
			return l.blockedLocked(seat, lane.Name, peer)
		}
		if seq, err = l.acceptLocked(pair, frame, true, false); err != nil {
			return breach("%v", err)
		}
	}
	routes := seat.routes(lane.Name)
	routes.last.set(key, peer)
	if _, bound := routes.bound.get(key); !bound && lane.Choose.Sticky {
		routes.bound.set(key, peer)
	}
	seat.sendLocked(&SocketSent{Type: SocketSentType, Lane: lane.Name, Seq: seq, To: peer}, nil, -1)
	return nil
}

func (l *Lanes) blockedLocked(seat *localSeat, lane, to string) error {
	seat.waitingPeer[waitKey{lane, to}] = true
	seat.sendLocked(&SocketBlocked{Type: SocketBlockedType, Lane: lane, To: &to}, nil, -1)
	return nil
}

type seatConn struct {
	conn   *net.UnixConn
	mu     sync.Mutex
	out    []outRecord
	wake   chan struct{}
	done   chan struct{}
	closed bool
}

type outRecord struct {
	data []byte
	fd   int
}

func newSeatConn(conn *net.UnixConn) *seatConn {
	return &seatConn{conn: conn, wake: make(chan struct{}, 1), done: make(chan struct{})}
}

func (c *seatConn) queue(record []byte, fd int) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		closeDescriptor(fd)
		return
	}
	c.out = append(c.out, outRecord{data: record, fd: fd})
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *seatConn) writeLoop() {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		batch := c.out
		c.out = nil
		c.mu.Unlock()
		for index, record := range batch {
			if err := writeRecordTo(c.conn, record); err != nil {
				for _, rest := range batch[index+1:] {
					closeDescriptor(rest.fd)
				}
				c.close()
				return
			}
		}
		if len(batch) > 0 {
			continue
		}
		select {
		case <-c.wake:
		case <-c.done:
			return
		}
	}
}

func (c *seatConn) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	pending := c.out
	c.out = nil
	close(c.done)
	c.mu.Unlock()
	for _, record := range pending {
		closeDescriptor(record.fd)
	}
	_ = c.conn.Close()
}
