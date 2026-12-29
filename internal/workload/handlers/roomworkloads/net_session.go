package roomworkloads

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

const netQueueLen = 256

type netSession struct {
	workloadID string
	members    [2]string
	tokens     [2]string
	rate       netRate

	buckets [2]netBucket

	queues [2]chan []byte
	done   chan struct{}
	send   sync.WaitGroup

	forwarding sync.WaitGroup

	conns      [2]atomic.Pointer[quic.Conn]
	directions [2]netCounters

	mu        sync.Mutex
	ended     bool
	started   bool
	connected [2]bool

	joined        [2]bool
	lastConnected time.Time
	notify        chan struct{}
	now           func() time.Time
}

type netCounters struct {
	packets, bytes, dropped atomic.Int64
}

type netRate struct {
	perSecond float64
	burst     float64
}

type netBucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

func (b *netBucket) take(rate netRate, now time.Time) bool {
	if rate.perSecond <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(rate.burst, b.tokens+now.Sub(b.last).Seconds()*rate.perSecond)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func newNetSession(workloadID, source, target string, rate netRate, now func() time.Time) (*netSession, error) {
	session := &netSession{workloadID: workloadID, members: [2]string{source, target}, rate: rate,
		done: make(chan struct{}), lastConnected: now(), notify: make(chan struct{}, 1), now: now}
	start := time.Now()
	for index := range session.tokens {
		token, err := newAccessToken()
		if err != nil {
			return nil, err
		}
		session.tokens[index] = token
		session.buckets[index].tokens, session.buckets[index].last = rate.burst, start
		session.queues[index] = make(chan []byte, netQueueLen)
	}
	return session, nil
}

func (s *netSession) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.ended {
		return
	}
	s.started = true
	for index := range s.queues {
		s.send.Add(1)
		go s.sender(index)
	}
}

func (s *netSession) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *netSession) attach(index int, conn *quic.Conn) (bool, bool) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return false, false
	}
	previous := s.conns[index].Swap(conn)
	s.forwarding.Add(1)
	s.connected[index], s.joined[index] = true, true
	peer := s.connected[1-index]
	s.mu.Unlock()
	if previous != nil && previous != conn {
		_ = previous.CloseWithError(NetCloseReplaced, "the member connected again")
	}
	s.signal()
	return peer, true
}

func (s *netSession) detach(index int, conn *quic.Conn) {
	s.mu.Lock()
	if s.conns[index].CompareAndSwap(conn, nil) {
		s.connected[index] = false
		s.lastConnected = s.now()
	}
	s.mu.Unlock()
	s.signal()
}

func (s *netSession) forward(index int, conn *quic.Conn) {
	defer s.forwarding.Done()
	defer s.detach(index, conn)
	for {
		data, err := conn.ReceiveDatagram(conn.Context())
		if err != nil {
			return
		}
		s.relay(index, data)
	}
}

func (s *netSession) relay(index int, data []byte) {
	counters := &s.directions[index]
	if !s.buckets[index].take(s.rate, time.Now()) ||
		len(data) < contracts.RoomNetMinDatagramBytes || len(data) > contracts.RoomNetMaxDatagramBytes ||
		s.conns[1-index].Load() == nil {
		counters.dropped.Add(1)
		return
	}
	select {
	case <-s.done:
		counters.dropped.Add(1)
		return
	default:
	}
	select {
	case s.queues[index] <- data:
	default:
		counters.dropped.Add(1)
	}
}

func (s *netSession) sender(index int) {
	defer s.send.Done()
	counters := &s.directions[index]
	for {
		select {
		case <-s.done:
			return
		case data := <-s.queues[index]:
			peer := s.conns[1-index].Load()
			if peer == nil || peer.SendDatagram(data) != nil {
				counters.dropped.Add(1)
				continue
			}
			counters.packets.Add(1)
			counters.bytes.Add(int64(len(data)))
		}
	}
}

func (s *netSession) end(reason string) bool {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return false
	}
	s.ended, s.connected = true, [2]bool{}
	s.mu.Unlock()

	s.closeConnections(NetCloseEnded, reason)
	s.forwarding.Wait()
	close(s.done)
	s.send.Wait()

	for index := range s.queues {
		for len(s.queues[index]) > 0 {
			<-s.queues[index]
			s.directions[index].dropped.Add(1)
		}
	}
	return true
}

func (s *netSession) closeConnections(code quic.ApplicationErrorCode, reason string) {
	for index := range s.conns {
		if conn := s.conns[index].Load(); conn != nil {
			_ = conn.CloseWithError(code, reason)
		}
	}
}

func (s *netSession) idleSince() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected[0] || s.connected[1] {
		return time.Time{}
	}
	return s.lastConnected
}

func (s *netSession) counters() contracts.RoomNetCounters {
	direction := func(index int) contracts.RoomNetDirectionCounters {
		counters := &s.directions[index]
		return contracts.RoomNetDirectionCounters{Packets: counters.packets.Load(), Bytes: counters.bytes.Load(),
			Dropped: counters.dropped.Load()}
	}
	return contracts.RoomNetCounters{SourceToTarget: direction(0), TargetToSource: direction(1)}
}

func (s *netSession) progress() contracts.NetProgressDetails {
	counters := s.counters()
	s.mu.Lock()
	state := contracts.RoomNetTargetJoining
	if s.connected[1] {
		state = contracts.RoomNetTargetActive
	}
	s.mu.Unlock()
	return contracts.NewNetProgress(counters, contracts.RoomNetTargetState{TargetMemberID: s.members[1], State: state})
}

func (s *netSession) result(reason string) (contracts.NetResultDetails, int64) {
	counters := s.counters()
	s.mu.Lock()
	target := contracts.RoomNetTargetState{TargetMemberID: s.members[1], State: contracts.RoomNetTargetCompleted}
	if !s.joined[1] {
		joinTimeout := contracts.RoomNetReasonTargetJoinTimeout
		target.State, target.Reason = contracts.RoomNetTargetDropped, &joinTimeout
	}
	s.mu.Unlock()
	return contracts.NetResultDetails{RoomNetCounters: counters, Targets: []contracts.RoomNetTargetState{target},
		TerminalReason: reason}, counters.Bytes()
}
