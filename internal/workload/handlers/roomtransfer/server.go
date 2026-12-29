package roomtransfer

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type sharedServer struct {
	listener     net.Listener
	http         *http.Server
	baseURL      string
	certificates *workerCertificates
	mu           sync.RWMutex
	sessions     map[string]*session
	done         chan struct{}
	err          error
}

func (h *Handler) sharedServer(storage bool) (*sharedServer, error) {
	h.serverMu.Lock()
	defer h.serverMu.Unlock()
	server := h.server
	listen, advertise := h.config.ListenAddress, h.config.AdvertiseURL
	if storage {
		server, listen, advertise = h.storageServer, h.config.StorageListenAddress, h.config.StorageAdvertiseURL
	}
	if server != nil {
		select {
		case <-server.done:
			return nil, server.failure()
		default:
			return server, nil
		}
	}
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	baseURL, err := advertisedURL(advertise, listener.Addr())
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	shared := &sharedServer{listener: listener, baseURL: baseURL, sessions: make(map[string]*session), done: make(chan struct{})}
	if storage {
		shared.listener, shared.certificates = secureWorkerListener(listener, h.now)
	}
	shared.http = &http.Server{Handler: shared, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Minute, WriteTimeout: 30 * time.Minute, IdleTimeout: time.Minute}
	if storage {
		h.storageServer = shared
	} else {
		h.server = shared
	}
	go shared.serve()
	return shared, nil
}

func (s *sharedServer) serve() {
	err := s.http.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) {
		err = errors.New("room transfer direct server stopped")
	}
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	close(s.done)
}

func (s *sharedServer) add(id string, value *session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if _, exists := s.sessions[id]; exists {
		return errors.New("room transfer session is already active")
	}
	s.sessions[id] = value
	return nil
}

func (s *sharedServer) remove(id string) { s.mu.Lock(); delete(s.sessions, id); s.mu.Unlock() }
func (s *sharedServer) failure() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.err != nil {
		return s.err
	}
	return errors.New("room transfer direct server stopped")
}

func (s *sharedServer) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[0] != "v1" || parts[1] != "room-transfers" {
		refuseUnauthenticated(response, "404 page not found", http.StatusNotFound)
		return
	}
	sessionID, err := url.PathUnescape(parts[2])
	if err != nil {
		refuseUnauthenticated(response, "404 page not found", http.StatusNotFound)
		return
	}
	s.mu.RLock()
	active := s.sessions[sessionID]
	s.mu.RUnlock()
	if active == nil {
		refuseUnauthenticated(response, "404 page not found", http.StatusNotFound)
		return
	}
	active.ServeHTTP(response, request, parts[3:])
}

func advertisedURL(configured string, address net.Addr) (string, error) {
	_, port, err := net.SplitHostPort(address.String())
	if err != nil {
		return "", err
	}
	if configured == "" {
		return "http://127.0.0.1:" + port, nil
	}
	return strings.TrimRight(strings.ReplaceAll(configured, "{port}", port), "/"), nil
}

func pathToken(lease contracts.TunnelLease) string {
	for _, endpoint := range lease.Endpoints {
		if token := strings.TrimSpace(endpoint.Headers["X-Beam-Path-Token"]); token != "" {
			return token
		}
	}
	return ""
}

func bearer(request *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "))
}
func secureEqual(left, right string) bool {
	return left != "" && right != "" && subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}
func randomToken(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}
func receiptKey(memberID string, index int64) string {
	return memberID + ":" + strconv.FormatInt(index, 10)
}
