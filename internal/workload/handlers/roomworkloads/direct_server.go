package roomworkloads

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
)

const (
	roomMessagesPath = "room-messages"
	roomStreamsPath  = "room-streams"
)

type DirectServerConfig struct {
	ListenAddress string
	AdvertiseURL  string

	Relayed bool
}

type DirectServer struct {
	config DirectServerConfig
	now    func() time.Time

	mu           sync.Mutex
	listener     net.Listener
	http         *http.Server
	baseURL      string
	certificates *workertls.Certificates

	sessionsMu sync.RWMutex
	messages   map[string]*messageSession
	streams    map[string]*streamSession

	mounts map[string]map[string]*mount

	passthroughMu sync.RWMutex
	passthrough   map[string][]*passthroughEntry

	relayed    *chanListener
	relayBase  string
	relayBases []*relayBaseEntry

	routed map[string]bool
}

type MountHandler func(response http.ResponseWriter, request *http.Request, parts []string)

type mount struct{ handler MountHandler }

func NewDirectServer(config DirectServerConfig) *DirectServer {
	server := &DirectServer{config: config, now: time.Now, messages: make(map[string]*messageSession),
		streams: make(map[string]*streamSession), mounts: make(map[string]map[string]*mount), passthrough: map[string][]*passthroughEntry{}}
	if config.Relayed {
		server.relayed, server.routed = newChanListener(), map[string]bool{}
	}
	return server
}

func (s *DirectServer) RegisterPassthrough(serverName string, handler PassthroughHandler) (func(), bool) {
	name := strings.ToLower(serverName)
	if slices.Contains(s.ServerNames(), name) {
		return nil, false
	}
	entry := &passthroughEntry{handler: handler}
	s.passthroughMu.Lock()
	s.passthrough[name] = append(s.passthrough[name], entry)
	s.passthroughMu.Unlock()
	return func() {
		s.passthroughMu.Lock()
		remaining := slices.DeleteFunc(s.passthrough[name], func(candidate *passthroughEntry) bool { return candidate == entry })
		if len(remaining) == 0 {
			delete(s.passthrough, name)
		} else {
			s.passthrough[name] = remaining
		}
		s.passthroughMu.Unlock()
	}, true
}

type passthroughEntry struct{ handler PassthroughHandler }

func (s *DirectServer) passthroughFor(serverName string) PassthroughHandler {
	s.passthroughMu.RLock()
	defer s.passthroughMu.RUnlock()
	if entries := s.passthrough[serverName]; len(entries) > 0 {
		return entries[len(entries)-1].handler
	}
	return nil
}

func (s *DirectServer) SetRelayBase(baseURL string) func() {
	entry := &relayBaseEntry{url: baseURL}
	s.mu.Lock()
	s.relayBases = append(s.relayBases, entry)
	s.applyRelayBaseLocked()
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.relayBases = slices.DeleteFunc(s.relayBases, func(candidate *relayBaseEntry) bool { return candidate == entry })
		s.applyRelayBaseLocked()
		s.mu.Unlock()
	}
}

type relayBaseEntry struct{ url string }

func (s *DirectServer) applyRelayBaseLocked() {
	s.relayBase = ""
	if count := len(s.relayBases); count > 0 {
		s.relayBase = s.relayBases[count-1].url
	}
	if s.http != nil && s.relayBase != "" {
		s.baseURL = s.relayBase
	}
}

var relayedRouteWait = 5 * time.Second

func (s *DirectServer) awaitRouted(baseURL, fingerprint string) {
	name := workertls.ServerName(fingerprint)
	s.mu.Lock()
	known := s.routed[name]
	s.mu.Unlock()
	parsed, err := url.Parse(baseURL)
	if known || err != nil || parsed.Host == "" {
		return
	}
	config := &tls.Config{ServerName: name, MinVersion: tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != fingerprint {
				return errors.New("not this server")
			}
			return nil
		}}
	deadline := time.Now().Add(relayedRouteWait)
	for time.Now().Before(deadline) {
		dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: time.Second}, Config: config}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn, err := dialer.DialContext(ctx, "tcp", parsed.Host)
		cancel()
		if err == nil {
			_ = conn.Close()
			s.mu.Lock()
			s.routed[name] = true
			s.mu.Unlock()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Printf("relayed listener: the relay does not route %s yet; announcing it anyway", name)
}

func (s *DirectServer) Attach(kindPath, id string, handler MountHandler) func() {
	entry := &mount{handler: handler}
	s.sessionsMu.Lock()
	if s.mounts[kindPath] == nil {
		s.mounts[kindPath] = make(map[string]*mount)
	}
	s.mounts[kindPath][id] = entry
	s.sessionsMu.Unlock()
	return func() {
		s.sessionsMu.Lock()
		if s.mounts[kindPath][id] == entry {
			delete(s.mounts[kindPath], id)
		}
		s.sessionsMu.Unlock()
	}
}

func (s *DirectServer) Feed(conn net.Conn) error {
	if s.relayed == nil {
		_ = conn.Close()
		return errors.New("only a relayed direct server takes fed connections")
	}
	if _, _, err := s.ready(); err != nil {
		_ = conn.Close()
		return err
	}
	return s.relayed.feed(conn)
}

func (s *DirectServer) ServerNames() []string {
	s.mu.Lock()
	certificates := s.certificates
	s.mu.Unlock()
	if certificates == nil {
		return nil
	}
	return certificates.ServerNames()
}

func (s *DirectServer) Mount(kindPath, id string, expiresAt time.Time, handler MountHandler) (string, string, func(), error) {
	if kindPath == "" || kindPath == roomMessagesPath || kindPath == roomStreamsPath || id == "" || handler == nil {
		return "", "", nil, errors.New("a mounted session needs its own kind path, an id and a handler")
	}
	baseURL, certificates, err := s.ready()
	if err != nil {
		return "", "", nil, err
	}
	fingerprint, err := certificates.ForLease(expiresAt)
	if err != nil {
		return "", "", nil, err
	}
	if s.relayed != nil {

		s.awaitRouted(baseURL, fingerprint)
	}
	entry := &mount{handler: handler}
	s.sessionsMu.Lock()
	if s.mounts[kindPath] == nil {
		s.mounts[kindPath] = make(map[string]*mount)
	}
	s.mounts[kindPath][id] = entry
	s.sessionsMu.Unlock()
	unmount := func() {
		s.sessionsMu.Lock()
		if s.mounts[kindPath][id] == entry {
			delete(s.mounts[kindPath], id)
		}
		s.sessionsMu.Unlock()
	}
	return baseURL, fingerprint, unmount, nil
}

func ValidateDirectServerConfig(config DirectServerConfig) error {
	if _, _, err := net.SplitHostPort(strings.TrimSpace(config.ListenAddress)); err != nil {
		return errors.New("direct room listen address must be host:port")
	}
	parsed, err := url.Parse(strings.ReplaceAll(config.AdvertiseURL, "{port}", "1"))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.ForceQuery || parsed.Fragment != "" {
		return errors.New("direct room endpoints require a clean HTTPS advertise URL")
	}
	return nil
}

func (s *DirectServer) Listen() error {
	_, _, err := s.ready()
	return err
}

func (s *DirectServer) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.http == nil {
		return nil
	}
	return s.http.Close()
}

var ErrRelayPending = errors.New("no relay serves this Worker yet")

func (s *DirectServer) ready() (string, *workertls.Certificates, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.relayed != nil && s.relayBase == "" {

		return "", nil, ErrRelayPending
	}
	if s.http != nil {
		return s.baseURL, s.certificates, nil
	}
	var listener net.Listener
	var baseURL string
	if s.relayed != nil {
		listener, baseURL = s.relayed, s.relayBase
	} else {
		if err := ValidateDirectServerConfig(s.config); err != nil {
			return "", nil, err
		}
		raw, err := net.Listen("tcp", s.config.ListenAddress)
		if err != nil {
			return "", nil, err
		}
		if baseURL, err = advertisedURL(s.config.AdvertiseURL, raw.Addr()); err != nil {
			_ = raw.Close()
			return "", nil, err
		}

		listener = newPassthroughListener(raw, s.passthroughFor)
	}
	secure, certificates := workertls.WrapListener(listener, s.now)

	s.http = &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: time.Minute,
		WriteTimeout: time.Minute, IdleTimeout: 90 * time.Second}
	s.listener, s.baseURL, s.certificates = secure, baseURL, certificates
	server := s.http
	go func() { _ = server.Serve(secure) }()
	return baseURL, certificates, nil
}

func directSessionURL(baseURL, kindPath, sessionID string) string {
	return strings.TrimRight(baseURL, "/") + "/v1/" + kindPath + "/" + url.PathEscape(sessionID)
}

func (s *DirectServer) registerMessage(id string, session *messageSession) error {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if _, exists := s.messages[id]; exists {
		return errors.New("direct room message session is already active")
	}
	s.messages[id] = session
	return nil
}

func (s *DirectServer) unregisterMessage(id string) {
	s.sessionsMu.Lock()
	delete(s.messages, id)
	s.sessionsMu.Unlock()
}

func (s *DirectServer) registerStream(id string, session *streamSession) error {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	if _, exists := s.streams[id]; exists {
		return errors.New("direct room stream session is already active")
	}
	s.streams[id] = session
	return nil
}

func (s *DirectServer) unregisterStream(id string, session *streamSession) {
	s.sessionsMu.Lock()
	if s.streams[id] == session {
		delete(s.streams, id)
	}
	s.sessionsMu.Unlock()
}

func (s *DirectServer) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	parts := strings.Split(strings.Trim(request.URL.EscapedPath(), "/"), "/")
	if len(parts) < 3 || parts[0] != "v1" {
		http.NotFound(response, request)
		return
	}
	for index := range parts {
		unescaped, err := url.PathUnescape(parts[index])
		if err != nil {
			http.NotFound(response, request)
			return
		}
		parts[index] = unescaped
	}
	switch parts[1] {
	case roomMessagesPath:
		s.sessionsMu.RLock()
		session := s.messages[parts[2]]
		s.sessionsMu.RUnlock()
		serveMessage(session, response, request, parts[3:])
	case roomStreamsPath:
		s.sessionsMu.RLock()
		session := s.streams[parts[2]]
		s.sessionsMu.RUnlock()
		serveStream(session, response, request, parts[3:])
	default:
		s.sessionsMu.RLock()
		entry := s.mounts[parts[1]][parts[2]]
		s.sessionsMu.RUnlock()
		if entry == nil {
			http.NotFound(response, request)
			return
		}
		entry.handler(response, request, parts[3:])
	}
}

func advertisedURL(configured string, address net.Addr) (string, error) {
	_, port, err := net.SplitHostPort(address.String())
	if err != nil {
		return "", err
	}
	value := strings.ReplaceAll(configured, "{port}", port)
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("direct room advertise URL is invalid")
	}
	return strings.TrimRight(value, "/"), nil
}

func newAccessToken() (string, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}
