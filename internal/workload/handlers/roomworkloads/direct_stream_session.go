package roomworkloads

import (
	"slices"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type streamSession struct {
	handler      *DirectStreamHandler
	epoch        uint64
	attempt      uint64
	policy       string
	maxBuffer    int64
	liveness     time.Duration
	expiresAt    time.Time
	sourceToken  string
	targetTokens []contracts.RoomStreamTargetToken
	members      []string

	mu             sync.Mutex
	notify         chan struct{}
	version        uint64
	state          string
	terminal       string
	baseKnown      bool
	base           uint64
	accepted       uint64
	committed      uint64
	finalKnown     bool
	final          uint64
	frames         map[uint64][]byte
	held           map[uint64]*heldFrame
	heldBytes      int64
	buffered       int64
	committedBytes int64
	baseAt         time.Time
	source         streamPeer
	sourceActive   bool
	targets        map[string]*streamTarget
	windowFullAt   time.Time
	progressDirty  bool
	committedOnce  bool
	lastProgress   time.Time
}

type streamPeer struct {
	inFlight int
	lastSeen time.Time
}

type streamTarget struct {
	peer      streamPeer
	joined    bool
	state     string
	delivered uint64
	served    uint64
	reason    *string
}

type heldFrame struct {
	data    []byte
	waiters int
}

type streamRole struct {
	source bool
	member string
}

func newStreamSession(h *DirectStreamHandler, identity contracts.RoomWorkloadIdentity,
	assignment contracts.RoomWorkerSpec[contracts.StreamUnitDetails]) (*streamSession, error) {
	sourceToken, err := newAccessToken()
	if err != nil {
		return nil, err
	}
	now := h.now()
	session := &streamSession{handler: h, epoch: identity.Epoch, attempt: identity.Attempt,
		policy: assignment.Details.BackpressurePolicy, maxBuffer: assignment.Details.MaxBufferBytes,
		liveness: time.Duration(assignment.Details.HeartbeatTimeoutMS) * time.Millisecond, expiresAt: identity.ExpiresAt, sourceToken: sourceToken, notify: make(chan struct{}), state: streamOpen,
		frames: make(map[uint64][]byte), held: make(map[uint64]*heldFrame), source: streamPeer{lastSeen: now},
		targets: make(map[string]*streamTarget, len(assignment.Targets)), lastProgress: now}
	for _, target := range assignment.Targets {
		token, err := newAccessToken()
		if err != nil {
			return nil, err
		}
		session.targetTokens = append(session.targetTokens,
			contracts.RoomStreamTargetToken{TargetMemberID: target.MemberID, AccessToken: token})
		session.members = append(session.members, target.MemberID)
		session.targets[target.MemberID] = &streamTarget{state: contracts.RoomStreamTargetJoining}
	}
	slices.Sort(session.members)
	return session, nil
}

func (s *streamSession) close() {
	s.mu.Lock()
	if s.state != streamEnded {
		s.endLocked("")
	}
	s.mu.Unlock()
}

func liveTarget(state string) bool {
	return state == contracts.RoomStreamTargetJoining || state == contracts.RoomStreamTargetActive
}

func (s *streamSession) signalLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *streamSession) changeLocked() {
	s.version++
	s.progressDirty = true
	s.signalLocked()
}

func (s *streamSession) endLocked(terminal string) {
	if s.state == streamEnded {
		return
	}
	s.state, s.terminal = streamEnded, terminal
	s.frames, s.held, s.heldBytes = nil, nil, 0
	s.changeLocked()
}

func (s *streamSession) setTargetLocked(target *streamTarget, state string, reason *string) {
	if target.state == state {
		return
	}
	target.state, target.reason = state, reason
	s.changeLocked()
}

func (s *streamSession) failOpenTargetsLocked(reason string) {
	for _, member := range s.members {
		if target := s.targets[member]; liveTarget(target.state) {
			s.setTargetLocked(target, contracts.RoomStreamTargetFailed, &reason)
		}
	}
}

func (s *streamSession) declareBaseLocked(base uint64, now time.Time) bool {
	if s.baseKnown {
		return s.base == base
	}
	s.baseKnown, s.base, s.baseAt = true, base, now
	s.accepted, s.committed = base-1, base-1
	s.signalLocked()
	return true
}

func (s *streamSession) advanceLocked() {
	if s.state == streamEnded || !s.baseKnown {
		return
	}
	advanced := false
	for {
		frame, ok := s.held[s.accepted+1]
		if !ok {
			break
		}
		delete(s.held, s.accepted+1)
		s.heldBytes -= int64(len(frame.data))
		s.accepted++
		s.frames[s.accepted] = frame.data
		s.buffered += int64(len(frame.data))
		advanced = true
	}
	if advanced {
		s.signalLocked()
		s.settleLocked()
	}
}

func (s *streamSession) releaseHeldLocked(seq uint64) {
	frame, ok := s.held[seq]
	if !ok {
		return
	}
	frame.waiters--
	if frame.waiters <= 0 {
		delete(s.held, seq)
		s.heldBytes -= int64(len(frame.data))
	}
}

func (s *streamSession) commitLocked() {
	if !s.baseKnown || s.state == streamEnded {
		return
	}
	floor := s.base - 1
	commit := s.accepted
	for _, target := range s.targets {
		if liveTarget(target.state) {
			commit = min(commit, max(target.delivered, floor))
		}
	}
	if commit <= s.committed {
		return
	}
	for seq := s.committed + 1; seq <= commit; seq++ {
		size := int64(len(s.frames[seq]))
		s.committedBytes += size
		s.buffered -= size
		delete(s.frames, seq)
	}
	s.committed = commit
	if !s.committedOnce {
		s.committedOnce = true
		s.progressDirty = true
	}
	s.signalLocked()
}

func (s *streamSession) settleLocked() {
	s.commitLocked()
	if s.state == streamEnded {
		return
	}
	for _, target := range s.targets {
		if liveTarget(target.state) {
			return
		}
	}
	s.endLocked(contracts.RoomStreamEnded)
}

func (s *streamSession) advanceTargetLocked(target *streamTarget, delivered uint64) {
	target.delivered = max(target.delivered, delivered)
	if s.finalKnown && liveTarget(target.state) && target.delivered >= s.final {
		s.setTargetLocked(target, contracts.RoomStreamTargetCompleted, nil)
	}
	s.settleLocked()
}

func (s *streamSession) activateLocked(target *streamTarget) {
	if target.state == contracts.RoomStreamTargetJoining {
		s.setTargetLocked(target, contracts.RoomStreamTargetActive, nil)
	}
}

func (s *streamSession) evaluateLocked(now time.Time) {
	if s.state == streamEnded {
		return
	}
	if !now.Before(s.expiresAt) {
		s.endLocked(contracts.RoomStreamExpired)
		return
	}
	liveness := s.liveness

	if s.state == streamOpen && s.source.inFlight == 0 && now.Sub(s.source.lastSeen) >= liveness {
		s.failOpenTargetsLocked(contracts.RoomStreamReasonSourceLost)
		s.endLocked(contracts.RoomStreamSourceLost)
		return
	}
	for _, member := range s.members {
		target := s.targets[member]
		if !liveTarget(target.state) {
			continue
		}
		if !target.joined {
			if s.baseKnown && now.Sub(s.baseAt) >= liveness {
				reason := contracts.RoomStreamReasonTargetJoinTimeout
				s.setTargetLocked(target, contracts.RoomStreamTargetDropped, &reason)
			}
		} else if target.peer.inFlight == 0 && now.Sub(target.peer.lastSeen) >= liveness {
			reason := contracts.RoomStreamReasonTargetHeartbeatTimeout
			s.setTargetLocked(target, contracts.RoomStreamTargetDropped, &reason)
		}
	}
	if s.policy == "drop_oldest" && s.baseKnown {
		if s.maxBuffer-s.buffered < contracts.RoomStreamMaxFrameBytes {
			if s.windowFullAt.IsZero() {
				s.windowFullAt = now
			} else if now.Sub(s.windowFullAt) > s.handler.overrunGrace {

				for _, member := range s.members {
					target := s.targets[member]
					if liveTarget(target.state) && max(target.delivered, s.base-1) == s.committed {
						reason := contracts.RoomStreamReasonSlowTargetOverrun
						s.setTargetLocked(target, contracts.RoomStreamTargetDropped, &reason)
					}
				}
				s.windowFullAt = time.Time{}
			}
		} else {
			s.windowFullAt = time.Time{}
		}
	}
	s.settleLocked()
}

func (s *streamSession) progressDueLocked(now time.Time) (contracts.StreamProgressDetails, bool) {
	if s.state == streamEnded {
		return contracts.StreamProgressDetails{}, false
	}
	if !s.progressDirty && (!s.sourceActive || now.Sub(s.lastProgress) < s.handler.progressInterval) {
		return contracts.StreamProgressDetails{}, false
	}
	s.progressDirty, s.lastProgress = false, now
	return contracts.StreamProgressDetails{Sequence: s.committed, Bytes: s.committedBytes,
		BufferedBytes: s.buffered, Dropped: s.droppedLocked(), Targets: s.targetStatesLocked()}, true
}

func (s *streamSession) resultLocked() contracts.StreamResultDetails {
	return contracts.StreamResultDetails{Sequence: s.committed, Bytes: s.committedBytes, BufferedBytes: s.buffered,
		Dropped: s.droppedLocked(), Targets: s.targetStatesLocked(), TerminalReason: s.terminal}
}

func (s *streamSession) droppedLocked() int64 {
	dropped := int64(0)
	for _, target := range s.targets {
		if target.state == contracts.RoomStreamTargetDropped || target.state == contracts.RoomStreamTargetFailed {
			dropped++
		}
	}
	return dropped
}

func (s *streamSession) targetStatesLocked() []contracts.RoomStreamTargetState {
	states := make([]contracts.RoomStreamTargetState, 0, len(s.members))
	for _, member := range s.members {
		target := s.targets[member]
		states = append(states, contracts.RoomStreamTargetState{TargetMemberID: member, State: target.state,
			DeliveredThrough: target.delivered, Reason: target.reason})
	}
	return states
}

type streamReceipt struct {
	BaseSequence     uint64                            `json:"base_sequence"`
	AcceptedThrough  uint64                            `json:"accepted_through"`
	CommittedThrough uint64                            `json:"committed_through"`
	BufferedBytes    int64                             `json:"buffered_bytes"`
	MaxBufferBytes   int64                             `json:"max_buffer_bytes"`
	FinalSequence    *uint64                           `json:"final_sequence"`
	State            string                            `json:"state"`
	Targets          []contracts.RoomStreamTargetState `json:"targets"`
}

func (s *streamSession) receiptLocked() *streamReceipt {
	receipt := &streamReceipt{AcceptedThrough: s.accepted, CommittedThrough: s.committed, BufferedBytes: s.buffered,
		MaxBufferBytes: s.maxBuffer, FinalSequence: s.finalLocked(), State: s.state, Targets: s.targetStatesLocked()}
	if s.baseKnown {
		receipt.BaseSequence = s.base
	}
	return receipt
}

func (s *streamSession) finalLocked() *uint64 {
	if !s.finalKnown {
		return nil
	}
	final := s.final
	return &final
}
