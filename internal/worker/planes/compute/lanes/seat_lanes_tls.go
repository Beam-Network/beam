package lanes

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	LaneMountMaxLifetime = 24*time.Hour - 5*time.Minute
	LaneMountMargin      = time.Hour

	laneHelloTimeout = 15 * time.Second
)

type laneTicket struct {
	seat      string
	host      string
	expiresAt time.Time
}

type laneMount struct {
	runtime   runcontrol.SeatEndpoint
	expiresAt time.Time
	unmount   func()
}

func (s *SeatLanes) AttachServer(server host.WorkspaceServer) {
	s.mu.Lock()
	s.server = server
	s.mu.Unlock()
}

func (r *workerRun) setLanePeers(seatID string, peers []runcontrol.SeatLanePeer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(peers) == 0 {
		delete(r.lanePeers, seatID)
	} else {
		r.lanePeers[seatID] = peers
	}
	tickets := map[string]laneTicket{}
	for _, list := range r.lanePeers {
		for _, peer := range list {
			expiresAt, err := time.Parse(time.RFC3339Nano, peer.Ticket.ExpiresAt)
			if err != nil {
				continue
			}
			tickets[strings.ToLower(peer.Ticket.SHA256)] = laneTicket{seat: peer.SeatID, host: peer.Host, expiresAt: expiresAt}
		}
	}
	r.tickets = tickets
}

func (s *SeatLanes) MountLanes(_ context.Context, request runseat.LaneSeat) (runseat.LaneMount, error) {
	run, err := s.seat(request.RunID, request.SeatID, request.AttemptID)
	if err != nil {
		return runseat.LaneMount{}, err
	}
	run.mu.Lock()
	paired := len(run.lanePeers[request.SeatID]) > 0
	run.mu.Unlock()
	if !paired {
		return runseat.LaneMount{}, nil
	}
	s.mu.Lock()
	server := s.server
	s.mu.Unlock()
	if server == nil {
		return runseat.LaneMount{Unavailable: "this Worker has no compute TLS listener (--run-addr and --run-advertise-url, or --room-message-addr and --room-message-advertise-url): it carries no worker-tls pair"}, nil
	}
	runtime, err := run.mountLink(server, s.nodeID)
	if err != nil {
		return runseat.LaneMount{Unavailable: "mount run-streams/v1 on the Worker's TLS listener: " + err.Error()}, nil
	}
	return runseat.LaneMount{Runtime: &runtime}, nil
}

func (r *workerRun) mountLink(server host.WorkspaceServer, nodeID string) (runcontrol.SeatEndpoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.mount != nil && r.mount.expiresAt.Sub(now) > LaneMountMargin {
		return r.mount.runtime, nil
	}
	var expiresAt time.Time
	for _, ticket := range r.tickets {
		if ticket.expiresAt.After(expiresAt) {
			expiresAt = ticket.expiresAt
		}
	}
	if limit := now.Add(LaneMountMaxLifetime); expiresAt.After(limit) {
		expiresAt = limit
	}
	if !expiresAt.After(now) {
		return runcontrol.SeatEndpoint{}, errors.New("the lane tickets of the run have expired")
	}
	baseURL, fingerprint, unmount, err := server.Mount(runseat.RunStreamsMountPath, r.run, expiresAt, r.serveLink)
	if err != nil {
		return runcontrol.SeatEndpoint{}, err
	}

	r.mount = &laneMount{expiresAt: expiresAt, unmount: unmount, runtime: runcontrol.SeatEndpoint{
		Protocol: runcontrol.RunStreamsProtocol, BaseURL: baseURL, TLSCertificateSHA256: fingerprint, Host: nodeID,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano)}}
	return r.mount.runtime, nil
}

func (r *workerRun) unmount() {
	r.mu.Lock()
	mount := r.mount
	r.mount = nil
	r.mu.Unlock()
	if mount != nil {
		mount.unmount()
	}
}

func (r *workerRun) serveLink(response http.ResponseWriter, request *http.Request, parts []string) {
	if len(parts) != 0 {
		http.NotFound(response, request)
		return
	}
	if !UpgradeRequested(response, request, runstream.SchemaVersion) {
		return
	}
	digest := BearerDigest(request)
	r.mu.Lock()
	ticket, known := r.tickets[digest]
	r.mu.Unlock()
	if digest == "" || !known || !time.Now().Before(ticket.expiresAt) {
		WriteLaneError(response, http.StatusUnauthorized, "lane_forbidden", "the request does not carry a lane ticket of the run's pairs with this Worker")
		return
	}
	conn, err := SwitchProtocols(response, runstream.SchemaVersion)
	if err != nil {
		log.Printf("run %s lanes: upgrade the link of agent %s: %v", r.run, ticket.host, err)
		return
	}
	timer := time.AfterFunc(laneHelloTimeout, func() { _ = conn.Close() })
	err = r.lanes.Attach(ticket.host, runstream.CarrierWorkerTLS, conn)
	if !timer.Stop() && err == nil {
		err = errors.New("the agent's hello came too late")
	}
	if err != nil {
		log.Printf("run %s lanes: the worker-tls link of agent %s (seat %s's ticket): %v", r.run, ticket.host, ticket.seat, err)
	}
}

func UpgradeRequested(response http.ResponseWriter, request *http.Request, protocol string) bool {
	if request.Method == http.MethodGet && HeaderHasToken(request.Header, "Connection", "upgrade") &&
		strings.EqualFold(strings.TrimSpace(request.Header.Get("Upgrade")), protocol) {
		return true
	}
	response.Header().Set("Upgrade", protocol)
	WriteLaneError(response, http.StatusUpgradeRequired, "upgrade_required", "GET with Connection: Upgrade and Upgrade: "+protocol)
	return false
}

func BearerDigest(request *http.Request) string {
	token, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !found || token == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func SwitchProtocols(response http.ResponseWriter, protocol string) (*UpgradedConn, error) {
	hijacker, ok := response.(http.Hijacker)
	if !ok {
		WriteLaneError(response, http.StatusInternalServerError, "upgrade_unsupported", "the listener cannot upgrade this connection")
		return nil, errors.New("the listener cannot upgrade this connection")
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	if _, err := buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + protocol + "\r\n\r\n"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := buffered.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &UpgradedConn{Conn: conn, Reader: buffered.Reader}, nil
}

func WriteLaneError(response http.ResponseWriter, status int, code, message string) {
	body, _ := json.Marshal(map[string]string{"error": message, "code": code})
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_, _ = response.Write(body)
}

type UpgradedConn struct {
	net.Conn
	Reader *bufio.Reader
}

func (c *UpgradedConn) Read(p []byte) (int, error) { return c.Reader.Read(p) }

func (c *UpgradedConn) CloseWrite() error {
	half, ok := c.Conn.(interface{ CloseWrite() error })
	if !ok {
		return errors.New("the stream does not half-close")
	}
	return half.CloseWrite()
}

func HeaderHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
