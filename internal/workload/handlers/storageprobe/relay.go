package storageprobe

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

const (
	DefaultMaxConcurrent = 4
	connectTimeout       = 10 * time.Second
)

var pinnedPublicKeys = map[string][]string{
	"dev":  {"ZQEOHPP2QKl2qws-NJSYyMWIZ8x1-Vft-rX6Eaimfk4"},
	"prod": {"zV-FjN_CkYuuNQrT6uarJ8F9OJqwHGeRsgomZijSuKc"},
}

func PinnedPublicKeys(environment string) []string {
	return append([]string(nil), pinnedPublicKeys[environment]...)
}

type Emitter interface {
	Opened(contracts.StorageProbeRelayOpened) error
	Data(contracts.StorageProbeRelayData) error
	Close(contracts.StorageProbeRelayClose) error
}

type Config struct {
	Environment string

	WorkerID string

	PublicKeys    []string
	MaxConcurrent int

	Now     func() time.Time
	Resolve func(context.Context, string) ([]netip.Addr, error)
	Dial    func(context.Context, netip.AddrPort) (net.Conn, error)
}

type Service struct {
	environment   string
	workerID      string
	keys          map[string]ed25519.PublicKey
	maxConcurrent int
	now           func() time.Time
	resolve       func(context.Context, string) ([]netip.Addr, error)
	dial          func(context.Context, netip.AddrPort) (net.Conn, error)

	mu     sync.Mutex
	seen   map[string]time.Time
	active int
}

func New(config Config) (*Service, error) {
	environment := strings.TrimSpace(config.Environment)
	workerID := strings.TrimSpace(config.WorkerID)
	if environment == "" || workerID == "" {
		return nil, errors.New("storage probe relay requires the BeamCore environment and worker_id")
	}
	encodedKeys := config.PublicKeys
	if len(encodedKeys) == 0 {
		encodedKeys = PinnedPublicKeys(environment)
	}
	if len(encodedKeys) == 0 {
		return nil, fmt.Errorf("no storage probe relay public key is pinned for environment %q", environment)
	}
	keys := make(map[string]ed25519.PublicKey, len(encodedKeys))
	for _, encoded := range encodedKeys {
		key, err := contracts.ParseStorageProbeRelayPublicKey(encoded)
		if err != nil {
			return nil, err
		}
		keys[contracts.StorageProbeRelayKeyID(key)] = key
	}
	service := &Service{
		environment: environment, workerID: workerID, keys: keys, maxConcurrent: config.MaxConcurrent,
		now: config.Now, resolve: config.Resolve, dial: config.Dial, seen: make(map[string]time.Time),
	}
	if service.maxConcurrent <= 0 {
		service.maxConcurrent = DefaultMaxConcurrent
	}
	if service.now == nil {
		service.now = time.Now
	}
	if service.resolve == nil {
		service.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if service.dial == nil {
		service.dial = func(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", address.String())
		}
	}
	return service, nil
}

func (s *Service) KeyIDs() []string {
	ids := make([]string, 0, len(s.keys))
	for id := range s.keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (s *Service) Bind(orchestratorHotkey string, emitter Emitter) *Link {
	return &Link{service: s, hotkey: strings.TrimSpace(orchestratorHotkey), emitter: emitter, relays: make(map[string]*relay)}
}

type Link struct {
	service *Service
	hotkey  string
	emitter Emitter

	mu     sync.Mutex
	relays map[string]*relay
	closed bool
}

func (l *Link) Open(open contracts.StorageProbeRelayOpen) {
	if !contracts.ValidStorageProbeRelayID(open.RelayID) {
		return
	}
	intent, lifetime, reason := l.service.authorize(l.hotkey, open)
	if reason != "" {
		l.refuse(open.RelayID, reason)
		return
	}
	current := newRelay(l, intent, lifetime)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		l.service.release()
		return
	}
	l.relays[intent.RelayID] = current
	l.mu.Unlock()
	current.start()
}

func (l *Link) Data(frame contracts.StorageProbeRelayData) {
	if current := l.relay(frame.RelayID); current != nil {
		current.receive(frame)
	}
}

func (l *Link) Close(request contracts.StorageProbeRelayClose) {
	if current := l.relay(request.RelayID); current != nil {
		current.finish("", false)
	}
}

func (l *Link) CloseAll() {
	l.mu.Lock()
	l.closed = true
	relays := make([]*relay, 0, len(l.relays))
	for _, current := range l.relays {
		relays = append(relays, current)
	}
	l.mu.Unlock()
	for _, current := range relays {
		current.finish("", false)
	}
}

func (l *Link) relay(relayID string) *relay {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.relays[relayID]
}

func (l *Link) forget(relayID string, current *relay) {
	l.mu.Lock()
	if l.relays[relayID] == current {
		delete(l.relays, relayID)
	}
	l.mu.Unlock()
}

func (l *Link) refuse(relayID, reason string) {
	_ = l.emitter.Close(contracts.StorageProbeRelayClose{RelayID: relayID, Reason: reason})
}

func (s *Service) authorize(orchestratorHotkey string, open contracts.StorageProbeRelayOpen) (contracts.StorageProbeRelayIntent, time.Duration, string) {
	intent, err := contracts.ParseStorageProbeRelayIntent(open.Intent)
	if err != nil {
		return intent, 0, contracts.StorageProbeRelayIntentInvalid
	}
	key, ok := s.keys[intent.KeyID]
	if !ok || !contracts.VerifyStorageProbeRelayIntent(key, intent, open.Signature) {
		return intent, 0, contracts.StorageProbeRelayIntentInvalid
	}
	if intent.ValidateFields() != nil || intent.RelayID != open.RelayID || intent.Environment != s.environment ||
		intent.WorkerID != s.workerID || orchestratorHotkey == "" || intent.OrchestratorHotkey != orchestratorHotkey {
		return intent, 0, contracts.StorageProbeRelayIntentInvalid
	}
	now := s.now()
	if intent.CheckTime(now) != nil {
		return intent, 0, contracts.StorageProbeRelayIntentExpired
	}
	_, expiresAt, _ := intent.Window()
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, until := range s.seen {
		if !now.Before(until) {
			delete(s.seen, key)
		}
	}
	relayKey, nonceKey := "relay:"+intent.RelayID, "nonce:"+intent.Nonce
	_, relaySeen := s.seen[relayKey]
	_, nonceSeen := s.seen[nonceKey]
	s.seen[relayKey], s.seen[nonceKey] = expiresAt, expiresAt
	if relaySeen || nonceSeen {
		return intent, 0, contracts.StorageProbeRelayIntentReplayed
	}
	if s.active >= s.maxConcurrent {
		return intent, 0, contracts.StorageProbeRelayCapacityExhausted
	}
	s.active++
	return intent, expiresAt.Sub(now), ""
}

func (s *Service) release() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
}

type relay struct {
	link     *Link
	intent   contracts.StorageProbeRelayIntent
	lifetime time.Duration
	ctx      context.Context
	cancel   context.CancelFunc
	wake     chan struct{}

	done   atomic.Bool
	emitMu sync.Mutex

	mu      sync.Mutex
	conn    net.Conn
	opened  bool
	seqUp   int64
	bytesUp int64
	pending []byte
}

func newRelay(link *Link, intent contracts.StorageProbeRelayIntent, lifetime time.Duration) *relay {
	ctx, cancel := context.WithTimeout(context.Background(), lifetime)
	return &relay{link: link, intent: intent, lifetime: lifetime, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1)}
}

func (r *relay) start() {
	context.AfterFunc(r.ctx, func() {
		if errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
			r.finish(contracts.StorageProbeRelayTimeout, true)
		}
	})
	go r.run()
}

func (r *relay) run() {
	service := r.link.service
	addresses, err := r.addresses()
	if err != nil || len(addresses) == 0 {
		r.finish(r.failure(contracts.StorageProbeRelayDNSFailed), true)
		return
	}
	for _, address := range addresses {
		if !contracts.PublicAddressAllowed(address) {
			r.finish(contracts.StorageProbeRelayTargetNotAllowed, true)
			return
		}
	}
	dialCtx, cancelDial := context.WithTimeout(r.ctx, connectTimeout)

	conn, err := service.dial(dialCtx, netip.AddrPortFrom(preferredAddress(addresses), uint16(r.intent.Port)))
	cancelDial()
	if err != nil {
		r.finish(r.failure(contracts.StorageProbeRelayDialFailed), true)
		return
	}
	r.mu.Lock()
	if r.done.Load() {
		r.mu.Unlock()
		_ = conn.Close()
		return
	}
	r.conn = conn
	r.opened = true
	r.mu.Unlock()
	if !r.emit(func(emitter Emitter) error {
		return emitter.Opened(contracts.StorageProbeRelayOpened{RelayID: r.intent.RelayID})
	}) {
		return
	}
	go r.writeUpstream(conn)
	r.readDownstream(conn)
}

func (r *relay) addresses() ([]netip.Addr, error) {
	if address, literal := contracts.StorageProbeRelayIPLiteral(r.intent.Host); literal {
		return []netip.Addr{address}, nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, connectTimeout)
	defer cancel()
	return r.link.service.resolve(ctx, r.intent.Host)
}

func (r *relay) failure(reason string) string {
	if errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
		return contracts.StorageProbeRelayTimeout
	}
	return reason
}

func preferredAddress(addresses []netip.Addr) netip.Addr {
	for _, address := range addresses {
		if address.Unmap().Is4() {
			return address.Unmap()
		}
	}
	return addresses[0]
}

func (r *relay) readDownstream(conn net.Conn) {
	buffer := make([]byte, r.intent.MaxFrameBytes)
	var sequence, total int64
	for {
		remaining := r.intent.MaxBytesDown - total
		read, err := conn.Read(buffer[:min(r.intent.MaxFrameBytes, remaining+1)])
		if read > 0 {
			forward := min(int64(read), remaining)
			if forward > 0 {
				frame := contracts.StorageProbeRelayData{RelayID: r.intent.RelayID, Seq: sequence,
					Data: base64.StdEncoding.EncodeToString(buffer[:forward])}
				if !r.emit(func(emitter Emitter) error { return emitter.Data(frame) }) {
					return
				}
				sequence++
				total += forward
			}
			if int64(read) > remaining {
				r.finish(contracts.StorageProbeRelayByteCapReached, true)
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.finish(contracts.StorageProbeRelayEOF, true)
			} else {
				r.finish(contracts.StorageProbeRelayIOError, true)
			}
			return
		}
	}
}

func (r *relay) writeUpstream(conn net.Conn) {
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.wake:
		}
		r.mu.Lock()
		chunk := r.pending
		r.pending = nil
		r.mu.Unlock()
		if len(chunk) == 0 {
			continue
		}
		if _, err := conn.Write(chunk); err != nil {
			r.finish(contracts.StorageProbeRelayIOError, true)
			return
		}
	}
}

func (r *relay) receive(frame contracts.StorageProbeRelayData) {
	r.mu.Lock()
	if r.done.Load() {
		r.mu.Unlock()
		return
	}
	data, err := contracts.DecodeStorageProbeRelayData(frame.Data, r.intent.MaxFrameBytes)
	if !r.opened || err != nil || frame.Seq != r.seqUp {
		r.mu.Unlock()
		r.finish(contracts.StorageProbeRelayProtocolError, true)
		return
	}
	if r.bytesUp+int64(len(data)) > r.intent.MaxBytesUp {
		r.mu.Unlock()
		r.finish(contracts.StorageProbeRelayByteCapReached, true)
		return
	}
	r.seqUp++
	r.bytesUp += int64(len(data))
	r.pending = append(r.pending, data...)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *relay) emit(send func(Emitter) error) bool {
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	if r.done.Load() {
		return false
	}
	if err := send(r.link.emitter); err != nil {
		r.finish("", false)
		return false
	}
	return true
}

func (r *relay) finish(reason string, notify bool) {
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.cancel()
	r.mu.Lock()
	conn := r.conn
	r.pending = nil
	r.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	r.link.service.release()
	r.link.forget(r.intent.RelayID, r)
	if notify {
		r.emitMu.Lock()
		_ = r.link.emitter.Close(contracts.StorageProbeRelayClose{RelayID: r.intent.RelayID, Reason: reason})
		r.emitMu.Unlock()
	}
}
