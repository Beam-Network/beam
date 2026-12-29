package serve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

type ServeMounter interface {
	MountServe(ctx context.Context, mount runseat.ServeMount) (runseat.ServeMountReply, error)
	UnmountServe(ctx context.Context, seatID, attemptID string) error
}

type ServeMounts struct {
	server  host.WorkspaceServer
	scratch string
	now     func() time.Time

	mu     sync.Mutex
	mounts map[string]serveMountEntry
}

type serveMountEntry struct {
	attemptID string
	unmount   func()
}

func NewServeMounts(scratchRoot string, server host.WorkspaceServer) (*ServeMounts, error) {
	if server == nil {
		return nil, errors.New("serve seats need the Worker's compute TLS listener (--run-addr and --run-advertise-url, or --room-message-addr and --room-message-advertise-url)")
	}
	absolute, err := filepath.Abs(scratchRoot)
	if err != nil {
		return nil, err
	}
	return &ServeMounts{server: server, scratch: absolute, now: time.Now, mounts: map[string]serveMountEntry{}}, nil
}

var (
	relayPendingWait = 2 * time.Minute
	relayPendingPoll = 250 * time.Millisecond
)

func (m *ServeMounts) mount(ctx context.Context, seatID string, expiresAt time.Time, handler roomworkloads.MountHandler) (string, string, func(), error) {
	deadline := time.Now().Add(relayPendingWait)
	for {
		baseURL, fingerprint, unmount, err := m.server.Mount(runseat.ServeMountPath, seatID, expiresAt, handler)
		if !errors.Is(err, roomworkloads.ErrRelayPending) || !time.Now().Before(deadline) {
			return baseURL, fingerprint, unmount, err
		}
		select {
		case <-ctx.Done():
			return "", "", nil, fmt.Errorf("%w: %w", err, ctx.Err())
		case <-time.After(relayPendingPoll):
		}
	}
}

func (m *ServeMounts) MountServe(ctx context.Context, mount runseat.ServeMount) (runseat.ServeMountReply, error) {
	if err := mount.Validate(m.scratch, m.now()); err != nil {
		return runseat.ServeMountReply{}, err
	}
	expected, _ := hex.DecodeString(mount.TicketSHA256)
	expiresAt := mount.ExpiresAt
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host = "http", "serve-session"
			request.Out.Host = "serve-session"
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", mount.Socket)
			},
			MaxIdleConns: 8, IdleConnTimeout: 90 * time.Second,
		},

		FlushInterval: -1,
		ErrorHandler: func(response http.ResponseWriter, _ *http.Request, _ error) {
			WriteServeError(response, http.StatusBadGateway, "serve_runtime_unavailable", "the seat's serve session is not answering")
		},
	}
	handler := func(response http.ResponseWriter, request *http.Request, parts []string) {
		if !m.now().Before(expiresAt) {
			WriteServeError(response, http.StatusUnauthorized, "serve_forbidden", "the serve ticket has expired")
			return
		}
		token, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		digest := sha256.Sum256([]byte(token))
		if !found || subtle.ConstantTimeCompare(digest[:], expected) != 1 {
			WriteServeError(response, http.StatusUnauthorized, "serve_forbidden", "the request does not carry the seat's serve ticket")
			return
		}

		controller := http.NewResponseController(response)
		_ = controller.SetWriteDeadline(expiresAt)
		_ = controller.SetReadDeadline(expiresAt)

		_ = controller.EnableFullDuplex()
		escaped := make([]string, len(parts))
		for index, part := range parts {
			escaped[index] = url.PathEscape(part)
		}
		forwarded := request.Clone(request.Context())
		forwarded.URL = &url.URL{Path: "/" + strings.Join(parts, "/"), RawPath: "/" + strings.Join(escaped, "/"), RawQuery: request.URL.RawQuery}
		forwarded.RequestURI = ""
		proxy.ServeHTTP(response, forwarded)
	}
	baseURL, fingerprint, unmount, err := m.mount(ctx, mount.SeatID, expiresAt, handler)
	if err != nil {
		return runseat.ServeMountReply{}, err
	}
	m.mu.Lock()
	m.mounts[mount.SeatID] = serveMountEntry{attemptID: mount.AttemptID, unmount: unmount}
	m.mu.Unlock()
	return runseat.ServeMountReply{BaseURL: baseURL, TLSCertificateSHA256: fingerprint, ExpiresAt: expiresAt}, nil
}

func (m *ServeMounts) UnmountServe(_ context.Context, seatID, attemptID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.mounts[seatID]
	if !ok || entry.attemptID != attemptID {

		return nil
	}
	entry.unmount()
	delete(m.mounts, seatID)
	return nil
}

func WriteServeError(response http.ResponseWriter, status int, code, message string) {
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_, _ = response.Write(ServeErrorBody(code, message, false))
}

func ServeErrorBody(code, message string, retryable bool) []byte {
	encoded, _ := json.Marshal(map[string]any{"error": map[string]any{"code": code, "message": message, "retryable": retryable}})
	return append(encoded, '\n')
}
