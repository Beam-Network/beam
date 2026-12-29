package roomworkloads

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
)

const (
	NetCloseEnded quic.ApplicationErrorCode = 0

	NetCloseUnauthorized quic.ApplicationErrorCode = 1

	NetCloseProtocol quic.ApplicationErrorCode = 2

	NetCloseReplaced quic.ApplicationErrorCode = 3
)

const (
	netInitialPacketSize = contracts.RoomNetMaxDatagramBytes + 40 + 7
	netHelloLimit        = 4 << 10

	netHelloWait = 3 * time.Second

	netMaxPendingHellos = 1024
)

type netPrefixLimit struct {
	bits  int
	limit int
}

var (
	netIPv4PrefixLimits = []netPrefixLimit{{bits: 32, limit: 8}, {bits: 24, limit: 32}}
	netIPv6PrefixLimits = []netPrefixLimit{{bits: 64, limit: 8}, {bits: 56, limit: 16}, {bits: 48, limit: 32}}
)

type NetServerConfig struct {
	ListenAddress string

	AdvertiseAddress string
}

func ValidateNetServerConfig(config NetServerConfig) error {
	if _, _, err := net.SplitHostPort(strings.TrimSpace(config.ListenAddress)); err != nil {
		return errors.New("room network listen address must be host:port")
	}
	advertised := strings.ReplaceAll(config.AdvertiseAddress, "{port}", "1")
	if !contracts.ValidRoomNetQUICAddress(advertised) {
		return errors.New("room network advertise address must be host:port")
	}
	host, _, _ := net.SplitHostPort(advertised)
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return errors.New("room network advertise address needs a reachable host")
	}
	return nil
}

type NetServer struct {
	config           NetServerConfig
	now              func() time.Time
	handshakeTimeout time.Duration
	helloTimeout     time.Duration
	idleTimeout      time.Duration
	keepAlive        time.Duration

	pendingMu       sync.Mutex
	pending         int
	pendingByPrefix map[netip.Prefix]int
	pendingByHolder map[netip.Prefix][]*netPending
	pendingSeq      uint64
	maxPending      int
	ipv4Limits      []netPrefixLimit
	ipv6Limits      []netPrefixLimit

	mu           sync.Mutex
	udp          *net.UDPConn
	transport    *quic.Transport
	listener     *quic.Listener
	address      string
	certificates *workertls.Certificates
	closed       bool
	accepting    sync.WaitGroup

	tokensMu sync.RWMutex
	tokens   map[[sha256.Size]byte]netSlot
}

type netSlot struct {
	session *netSession
	index   int
}

func NewNetServer(config NetServerConfig) *NetServer {
	return &NetServer{config: config, now: time.Now, handshakeTimeout: 10 * time.Second, helloTimeout: netHelloWait,
		idleTimeout: 30 * time.Second, keepAlive: 10 * time.Second,
		pendingByPrefix: map[netip.Prefix]int{}, pendingByHolder: map[netip.Prefix][]*netPending{},
		maxPending: netMaxPendingHellos, ipv4Limits: netIPv4PrefixLimits, ipv6Limits: netIPv6PrefixLimits,
		tokens: make(map[[sha256.Size]byte]netSlot)}
}

func (s *NetServer) Listen() error {
	_, _, err := s.ready()
	return err
}

func (s *NetServer) Close() error {
	s.mu.Lock()
	listener, transport, udp := s.listener, s.transport, s.udp
	s.closed = true
	s.mu.Unlock()
	if listener == nil {
		return nil
	}
	s.tokensMu.RLock()
	sessions := map[*netSession]bool{}
	for _, slot := range s.tokens {
		sessions[slot.session] = true
	}
	s.tokensMu.RUnlock()
	for session := range sessions {
		session.closeConnections(NetCloseEnded, "worker shutting down")
	}
	err := errors.Join(listener.Close(), transport.Close())
	s.accepting.Wait()
	return errors.Join(err, udp.Close())
}

func (s *NetServer) LocalAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *NetServer) quicConfig() *quic.Config {
	return &quic.Config{EnableDatagrams: true, InitialPacketSize: netInitialPacketSize,
		HandshakeIdleTimeout: s.handshakeTimeout, MaxIdleTimeout: s.idleTimeout, KeepAlivePeriod: s.keepAlive,
		MaxIncomingStreams: 1, MaxIncomingUniStreams: -1}
}

func (s *NetServer) ready() (string, *workertls.Certificates, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", nil, errors.New("room network listener is closed")
	}
	if s.listener != nil {
		return s.address, s.certificates, nil
	}
	if err := ValidateNetServerConfig(s.config); err != nil {
		return "", nil, err
	}
	config, certificates := workertls.NewStore(s.now, workertls.ListenerOptions{NextProtos: []string{contracts.RoomNetALPN}})
	address, err := net.ResolveUDPAddr("udp", s.config.ListenAddress)
	if err != nil {
		return "", nil, err
	}
	udp, err := net.ListenUDP("udp", address)
	if err != nil {
		return "", nil, err
	}

	transport := &quic.Transport{Conn: udp, VerifySourceAddress: verifyEverySource}
	listener, err := transport.Listen(config, s.quicConfig())
	if err != nil {
		_ = transport.Close()
		_ = udp.Close()
		return "", nil, err
	}
	_, port, _ := net.SplitHostPort(udp.LocalAddr().String())
	s.udp, s.transport, s.listener, s.certificates = udp, transport, listener, certificates
	s.address = strings.ReplaceAll(s.config.AdvertiseAddress, "{port}", port)
	s.accepting.Add(1)
	go s.accept(listener)
	return s.address, certificates, nil
}

func (s *NetServer) accept(listener *quic.Listener) {
	defer s.accepting.Done()
	for {
		conn, err := listener.Accept(context.Background())
		if err != nil {
			return
		}
		pending, evicted, reason := s.reserveHello(conn.RemoteAddr(), conn)
		if evicted != nil {
			_ = evicted.conn.CloseWithError(NetCloseProtocol, "evicted: too many connections awaiting their hello")
		}
		if reason != "" {
			_ = conn.CloseWithError(NetCloseProtocol, reason)
			continue
		}
		go s.serve(conn, pending)
	}
}

func verifyEverySource(net.Addr) bool { return true }

type netPending struct {
	conn *quic.Conn

	prefixes []netip.Prefix
	held     bool

	seq uint64
}

func (p *netPending) holder() netip.Prefix { return p.prefixes[len(p.prefixes)-1] }

func (s *NetServer) netPrefixes(address net.Addr) ([]netip.Prefix, []int) {
	var ip netip.Addr
	if udp, ok := address.(*net.UDPAddr); ok {
		ip = udp.AddrPort().Addr().Unmap().WithZone("")
	}
	limits := s.ipv6Limits
	if ip.Is4() {
		limits = s.ipv4Limits
	} else if !ip.Is6() {

		ip, limits = netip.IPv6Unspecified(), s.ipv6Limits[:1]
	}
	prefixes, bounds := make([]netip.Prefix, len(limits)), make([]int, len(limits))
	for index, limit := range limits {
		prefixes[index], _ = ip.Prefix(limit.bits)
		bounds[index] = limit.limit
	}
	return prefixes, bounds
}

func (s *NetServer) reserveHello(address net.Addr, conn *quic.Conn) (*netPending, *netPending, string) {
	prefixes, bounds := s.netPrefixes(address)
	pending := &netPending{conn: conn, prefixes: prefixes, held: true}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for index, prefix := range prefixes {
		if s.pendingByPrefix[prefix] >= bounds[index] {
			return nil, nil, "too many connections from this network awaiting their hello"
		}
	}
	var evicted *netPending
	if s.pending >= s.maxPending {
		largest, ok := s.largestHolderLocked()
		if !ok || len(s.pendingByHolder[largest]) <= s.pendingByPrefix[pending.holder()] {
			return nil, nil, "too many connections awaiting their hello"
		}
		evicted = s.pendingByHolder[largest][0]
		s.releaseLocked(evicted)
	}
	s.pendingSeq++
	pending.seq = s.pendingSeq
	s.pending++
	for _, prefix := range prefixes {
		s.pendingByPrefix[prefix]++
	}
	s.pendingByHolder[pending.holder()] = append(s.pendingByHolder[pending.holder()], pending)
	return pending, evicted, ""
}

func (s *NetServer) largestHolderLocked() (netip.Prefix, bool) {
	var largest netip.Prefix
	most := 0
	var oldest uint64
	for holder, pending := range s.pendingByHolder {
		if len(pending) == 0 {
			continue
		}
		if len(pending) > most || (len(pending) == most && pending[0].seq < oldest) {
			largest, most, oldest = holder, len(pending), pending[0].seq
		}
	}
	return largest, most > 0
}

func (s *NetServer) releaseHello(pending *netPending) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if !pending.held {
		return false
	}
	s.releaseLocked(pending)
	return true
}

func (s *NetServer) releaseLocked(pending *netPending) {
	pending.held = false
	s.pending--
	for _, prefix := range pending.prefixes {
		if s.pendingByPrefix[prefix]--; s.pendingByPrefix[prefix] <= 0 {
			delete(s.pendingByPrefix, prefix)
		}
	}
	holder := pending.holder()
	list := s.pendingByHolder[holder]
	for index, other := range list {
		if other == pending {
			list = append(list[:index:index], list[index+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(s.pendingByHolder, holder)
	} else {
		s.pendingByHolder[holder] = list
	}
}

func (s *NetServer) pendingHellos() int {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return s.pending
}

func tokenKey(token string) [sha256.Size]byte { return sha256.Sum256([]byte(token)) }

func (s *NetServer) register(session *netSession) error {
	s.tokensMu.Lock()
	defer s.tokensMu.Unlock()
	for _, token := range session.tokens {
		if _, exists := s.tokens[tokenKey(token)]; exists {
			return errors.New("room network token is already registered")
		}
	}
	for index, token := range session.tokens {
		s.tokens[tokenKey(token)] = netSlot{session: session, index: index}
	}
	return nil
}

func (s *NetServer) unregister(session *netSession) {
	s.tokensMu.Lock()
	for _, token := range session.tokens {
		if slot, ok := s.tokens[tokenKey(token)]; ok && slot.session == session {
			delete(s.tokens, tokenKey(token))
		}
	}
	s.tokensMu.Unlock()
}

type netHello struct {
	Token      string `json:"token"`
	WorkloadID string `json:"workload_id,omitempty"`
}

type netWelcome struct {
	WorkloadID       string `json:"workload_id"`
	MemberID         string `json:"member_id"`
	PeerMemberID     string `json:"peer_member_id"`
	PeerConnected    bool   `json:"peer_connected"`
	MaxDatagramBytes int    `json:"max_datagram_bytes"`
}

func (s *NetServer) serve(conn *quic.Conn, pending *netPending) {
	slot, stream, peerConnected, ok := s.admit(conn, pending)
	if !ok {
		return
	}
	session, index := slot.session, slot.index
	welcome, _ := json.Marshal(netWelcome{WorkloadID: session.workloadID, MemberID: session.members[index],
		PeerMemberID: session.members[1-index], PeerConnected: peerConnected,
		MaxDatagramBytes: contracts.RoomNetMaxDatagramBytes})
	_ = stream.SetWriteDeadline(time.Now().Add(s.handshakeTimeout))
	if _, err := stream.Write(append(welcome, '\n')); err != nil {
		log.Printf("room network relay %s: welcome not sent: %v", session.workloadID, err)
	}
	_ = stream.Close()
	session.forward(index, conn)
}

func (s *NetServer) admit(conn *quic.Conn, pending *netPending) (netSlot, *quic.Stream, bool, bool) {
	defer s.releaseHello(pending)
	state := conn.ConnectionState()
	if !state.SupportsDatagrams.Remote || state.TLS.NegotiatedProtocol != contracts.RoomNetALPN {
		_ = conn.CloseWithError(NetCloseProtocol, "datagrams and ALPN beam-room-net/1 required")
		return netSlot{}, nil, false, false
	}

	deadline := time.Now().Add(s.helloTimeout)
	ctx, cancel := context.WithDeadline(conn.Context(), deadline)
	defer cancel()
	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		_ = conn.CloseWithError(NetCloseProtocol, "no hello stream")
		return netSlot{}, nil, false, false
	}
	_ = stream.SetReadDeadline(deadline)
	var hello netHello
	if err := json.NewDecoder(io.LimitReader(stream, netHelloLimit)).Decode(&hello); err != nil || hello.Token == "" {
		_ = conn.CloseWithError(NetCloseProtocol, "invalid hello")
		return netSlot{}, nil, false, false
	}
	if !s.releaseHello(pending) {

		return netSlot{}, nil, false, false
	}
	s.tokensMu.RLock()
	slot, ok := s.tokens[tokenKey(hello.Token)]
	s.tokensMu.RUnlock()
	if !ok || (hello.WorkloadID != "" && hello.WorkloadID != slot.session.workloadID) {
		_ = conn.CloseWithError(NetCloseUnauthorized, "unknown token")
		return netSlot{}, nil, false, false
	}
	peerConnected, admitted := slot.session.attach(slot.index, conn)
	if !admitted {
		_ = conn.CloseWithError(NetCloseEnded, "lease ended")
		return netSlot{}, nil, false, false
	}
	return slot, stream, peerConnected, true
}
