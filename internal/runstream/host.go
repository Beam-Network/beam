package runstream

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"
	"time"
)

type Keys interface {
	Sign(seat string, message []byte) ([]byte, error)

	SeatKey(seat string) (ed25519.PublicKey, bool)

	EngineKey(keyID string) (ed25519.PublicKey, bool)
}

type StaticKeys struct {
	Private map[string]ed25519.PrivateKey
	Public  map[string]ed25519.PublicKey
	Engine  map[string]ed25519.PublicKey
}

func (k StaticKeys) Sign(seat string, message []byte) ([]byte, error) {
	key, found := k.Private[seat]
	if !found {
		return nil, fmt.Errorf("runstream: no key for seat %s", seat)
	}
	return ed25519.Sign(key, message), nil
}

func (k StaticKeys) SeatKey(seat string) (ed25519.PublicKey, bool) {
	key, found := k.Public[seat]
	return key, found
}

func (k StaticKeys) EngineKey(keyID string) (ed25519.PublicKey, bool) {
	key, found := k.Engine[keyID]
	return key, found
}

type Mode uint8

const (
	ModeFrames Mode = iota

	ModeBytes
)

type LaneConfig struct {
	Name string
	Mode Mode

	FrameMaxBytes uint32

	WindowFrames uint64

	WindowBytes uint64

	Resume time.Duration

	ReceiptEveryFrames uint64
	ReceiptEvery       time.Duration

	RateBytesPerSecond uint64
}

func (lane *LaneConfig) normalize() error {
	if !laneName.MatchString(lane.Name) {
		return fmt.Errorf("runstream: lane name %q", lane.Name)
	}
	if lane.FrameMaxBytes == 0 || lane.FrameMaxBytes > MaxFrameBytes {
		return fmt.Errorf("runstream: lane %s: frame size 1..%d", lane.Name, MaxFrameBytes)
	}
	if lane.Mode == ModeFrames && (lane.WindowFrames < 1 || lane.WindowFrames > 64) {
		return fmt.Errorf("runstream: lane %s: window 1..64 frames", lane.Name)
	}
	if lane.WindowBytes == 0 {
		lane.WindowBytes = max(lane.WindowFrames, 1) * uint64(lane.FrameMaxBytes)
	}
	if lane.WindowBytes < uint64(lane.FrameMaxBytes) {
		return fmt.Errorf("runstream: lane %s: a byte window below the frame size", lane.Name)
	}
	if lane.Resume <= 0 {
		lane.Resume = 10 * time.Second
	}
	if lane.ReceiptEveryFrames == 0 {
		lane.ReceiptEveryFrames = 256
	}
	if lane.ReceiptEvery <= 0 {
		lane.ReceiptEvery = 30 * time.Second
	}
	return nil
}

type EventKind uint8

const (
	EventLost EventKind = iota + 1

	EventReceipt

	EventClosed

	EventCredit

	EventDelivery
)

type Event struct {
	Kind     EventKind
	Sender   bool
	Lane     string
	FromSeat string
	ToSeat   string
	StreamID [16]byte
	Seq      [2]uint64
	Reason   string
	Receipt  *Receipt
}

type HostConfig struct {
	RunID  string
	HostID string
	Keys   Keys

	Lanes []LaneConfig

	Epoch uint64

	Events func(Event)
	Now    func() time.Time

	Tick time.Duration
}

type Host struct {
	config HostConfig
	lanes  map[string]LaneConfig

	mu       sync.Mutex
	epoch    uint64
	seats    map[string]bool
	grants   map[grantKey]PairGrant
	sessions map[string]*Session
	closed   bool
}

type grantKey struct {
	lane, from, to string
	epoch          uint64
}

var (
	ErrNoGrant      = errors.New("runstream: no valid grant for the pair")
	ErrClosed       = errors.New("runstream: stream closed")
	ErrHostClosed   = errors.New("runstream: host closed")
	ErrNotLocalSeat = errors.New("runstream: not a local seat")

	ErrNoCredit = errors.New("runstream: no credit for the frame")
)

func NewHost(config HostConfig) (*Host, error) {
	if !idPattern.MatchString(config.RunID) || len(config.RunID) > 128 || !hostIDPattern.MatchString(config.HostID) {
		return nil, errors.New("runstream: run and host ids")
	}
	if config.Keys == nil {
		return nil, errors.New("runstream: no keys")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Tick <= 0 {
		config.Tick = 100 * time.Millisecond
	}
	if config.Events == nil {
		config.Events = func(Event) {}
	}
	if len(config.Lanes) > MaxLanes+MaxCollectives {
		return nil, fmt.Errorf("runstream: at most %d lanes and %d lane collectives", MaxLanes, MaxCollectives)
	}
	host := &Host{config: config, lanes: map[string]LaneConfig{}, epoch: config.Epoch, seats: map[string]bool{}, grants: map[grantKey]PairGrant{}, sessions: map[string]*Session{}}
	for _, lane := range config.Lanes {
		if err := lane.normalize(); err != nil {
			return nil, err
		}
		host.lanes[lane.Name] = lane
	}
	return host, nil
}

func (h *Host) AddSeat(seat string) {
	h.mu.Lock()
	h.seats[seat] = true
	h.mu.Unlock()
}

func (h *Host) AddGrants(grants ...PairGrant) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.addGrantsLocked(grants)
}

func (h *Host) addGrantsLocked(grants []PairGrant) error {
	var refused []string
	for _, grant := range grants {
		if err := h.checkGrant(grant); err != nil {
			refused = append(refused, err.Error())
			continue
		}
		h.grants[grantKey{grant.Lane, grant.FromSeat, grant.ToSeat, grant.Epoch}] = grant
	}
	if len(refused) > 0 {
		return fmt.Errorf("runstream: grants refused: %v", refused)
	}
	return nil
}

func (h *Host) checkGrant(grant PairGrant) error {
	if grant.RunID != h.config.RunID {
		return fmt.Errorf("%s %s→%s: another run", grant.Lane, grant.FromSeat, grant.ToSeat)
	}
	key, found := h.config.Keys.EngineKey(grant.EngineKeyID)
	if !found || !VerifyGrant(grant, key) {
		return fmt.Errorf("%s %s→%s: signature", grant.Lane, grant.FromSeat, grant.ToSeat)
	}
	return nil
}

func (h *Host) AdvanceEpoch(epoch uint64, grants ...PairGrant) error {
	h.mu.Lock()
	if epoch <= h.epoch {
		h.mu.Unlock()
		return fmt.Errorf("runstream: epoch %d is not after %d", epoch, h.epoch)
	}
	err := h.addGrantsLocked(grants)
	h.epoch = epoch
	sessions := make([]*Session, 0, len(h.sessions))
	for _, session := range h.sessions {
		sessions = append(sessions, session)
	}
	h.mu.Unlock()
	for _, session := range sessions {
		session.fence(epoch)
	}
	return err
}

func (h *Host) Epoch() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.epoch
}

func (h *Host) grant(lane, from, to string, epoch uint64, carrier string) (PairGrant, bool) {
	h.mu.Lock()
	grant, found := h.grantLocked(lane, from, to, epoch)
	h.mu.Unlock()
	if !found || grant.Carrier != carrier {
		return PairGrant{}, false
	}
	notAfter, err := time.Parse(time.RFC3339Nano, grant.NotAfter)
	if err != nil || !h.config.Now().Before(notAfter) {
		return PairGrant{}, false
	}
	return grant, true
}

func (h *Host) grantLocked(lane, from, to string, epoch uint64) (PairGrant, bool) {
	grant, found := h.grants[grantKey{lane, from, to, epoch}]
	if !found && h.lanes[lane].Mode == ModeBytes {
		grant, found = h.grants[grantKey{lane, to, from, epoch}]
	}
	return grant, found
}

func (h *Host) pairCarrier(lane, from, to string, epoch uint64) (string, bool) {
	h.mu.Lock()
	grant, found := h.grantLocked(lane, from, to, epoch)
	h.mu.Unlock()
	if !found {
		return "", false
	}
	if _, valid := h.grant(lane, from, to, epoch, grant.Carrier); !valid {
		return "", false
	}
	return grant.Carrier, true
}

func (h *Host) grantsFor(carrier string, peerSeats map[string]bool) []PairGrant {
	h.mu.Lock()
	defer h.mu.Unlock()
	var grants []PairGrant
	for key, grant := range h.grants {
		if grant.Carrier != carrier || key.epoch < h.epoch {
			continue
		}
		local, other := h.seats[key.from], key.to
		if !local {
			local, other = h.seats[key.to], key.from
		}
		if local && (peerSeats == nil || peerSeats[other]) {
			grants = append(grants, grant)
		}
	}
	return grants
}

func (h *Host) isLocal(seat string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seats[seat]
}

type SessionConfig struct {
	Peer    string
	Carrier string

	PeerSeats []string
}

func (h *Host) Session(config SessionConfig) (*Session, error) {
	if !hostIDPattern.MatchString(config.Peer) {
		return nil, fmt.Errorf("runstream: peer host %q", config.Peer)
	}
	if !contains(Carriers, config.Carrier) {
		return nil, fmt.Errorf("runstream: carrier %q", config.Carrier)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrHostClosed
	}
	var replaced *Session
	if session, found := h.sessions[config.Peer]; found {
		if session.carrier == config.Carrier {
			h.mu.Unlock()
			return session, nil
		}
		if session.attached.Load() {
			h.mu.Unlock()
			return nil, fmt.Errorf("runstream: the session with %s runs over %s", config.Peer, session.carrier)
		}
		replaced = session
	}
	session := newSession(h, config)
	h.sessions[config.Peer] = session
	h.mu.Unlock()
	if replaced != nil {
		replaced.Close()
	}
	return session, nil
}

func (h *Host) Close() {
	h.mu.Lock()
	h.closed = true
	sessions := make([]*Session, 0, len(h.sessions))
	for _, session := range h.sessions {
		sessions = append(sessions, session)
	}
	h.mu.Unlock()
	for _, session := range sessions {
		session.Close()
	}
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
