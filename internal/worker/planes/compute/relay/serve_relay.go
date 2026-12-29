package relay

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

var serveRelayBackWait = 10 * time.Second

const serveRelayIdleMax = 64

const serveRelayProbeWait = 10 * time.Second

const serveRelaySplicesMax = 512

const serveRelayNamesMax = 64

type PassthroughServer interface {
	RegisterPassthrough(serverName string, handler roomworkloads.PassthroughHandler) (func(), bool)
}

type idleBack struct {
	conn    net.Conn
	claimed bool
	done    chan struct{}

	n   int
	err error
}

type serveRelayHub struct {
	relay  runseat.Relay
	server PassthroughServer

	mu        sync.Mutex
	idle      []*idleBack
	available chan struct{}
	names     map[string]func()
	proving   map[string]bool
	active    map[net.Conn]struct{}
	closed    bool
	inbound   atomic.Int64
	outbound  atomic.Int64
	clients   atomic.Int64
}

func newServeRelayHub(relay runseat.Relay, server PassthroughServer) *serveRelayHub {
	return &serveRelayHub{relay: relay, server: server, available: make(chan struct{}, 1), names: map[string]func(){},
		proving: map[string]bool{}, active: map[net.Conn]struct{}{}}
}

func serveRelayFingerprint(name string) string {
	labels, found := strings.CutSuffix(name, ".room-worker.invalid")
	first, second, split := strings.Cut(labels, ".")
	if !found || !split || len(first) != 32 || len(second) != 32 {
		return ""
	}
	fingerprint := first + second
	if _, err := hex.DecodeString(fingerprint); err != nil || strings.ToLower(fingerprint) != fingerprint {
		return ""
	}
	return fingerprint
}

func (h *serveRelayHub) back(response http.ResponseWriter, request *http.Request, parts []string) {
	if len(parts) != 0 {
		http.NotFound(response, request)
		return
	}
	if !lanes.UpgradeRequested(response, request, runseat.ServeRelayUpgrade) {
		return
	}
	if digest := lanes.BearerDigest(request); digest == "" || digest != h.relay.Serve.TicketSHA256 {
		lanes.WriteLaneError(response, http.StatusUnauthorized, "relay_forbidden", "the request does not carry this serve relay's ticket")
		return
	}

	unproved := ""
	h.mu.Lock()
	for _, name := range strings.Split(request.Header.Get(runseat.ServeRelayNamesHeader), ",") {
		if name = strings.ToLower(strings.TrimSpace(name)); serveRelayFingerprint(name) != "" && h.names[name] == nil && !h.proving[name] {
			unproved = name
			h.proving[name] = true
			break
		}
	}
	h.mu.Unlock()
	if unproved != "" {
		defer func() {
			h.mu.Lock()
			delete(h.proving, unproved)
			h.mu.Unlock()
		}()
	}
	conn, err := lanes.SwitchProtocols(response, runseat.ServeRelayUpgrade)
	if err != nil {
		return
	}
	if unproved != "" {
		proved := proveServerName(conn, unproved, h.relay.RelayID, h.relay.Serve.TicketSHA256)
		_ = conn.Close()
		if !proved {
			log.Printf("run %s serve relay %s: the serving Worker did not prove %s", h.relay.RunID, h.relay.RelayID, unproved)
			return
		}
		h.mu.Lock()
		if !h.closed && h.names[unproved] == nil && len(h.names) < serveRelayNamesMax {
			if unregister, registered := h.server.RegisterPassthrough(unproved, h.splice); registered {
				h.names[unproved] = unregister
			}
		}
		h.mu.Unlock()
		return
	}
	h.keepIdle(conn)
}

func proveServerName(conn net.Conn, name, relayID, ticketSHA256 string) bool {
	fingerprint := serveRelayFingerprint(name)
	_ = conn.SetDeadline(time.Now().Add(serveRelayProbeWait))
	client := tls.Client(conn, &tls.Config{ServerName: name, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != fingerprint {
				return errors.New("another certificate")
			}
			return nil
		}})
	if client.Handshake() != nil {
		return false
	}
	state := client.ConnectionState()
	exported, err := state.ExportKeyingMaterial(runseat.ServeRelayProofLabel, nil, 32)
	if err != nil {
		return false
	}
	request := "GET /v1/" + runseat.ServeRelayMountPath + "/" + relayID + "/" + runseat.ServeRelayProof + " HTTP/1.1\r\nHost: " + name +
		"\r\nConnection: close\r\n\r\n"
	if _, err := client.Write([]byte(request)); err != nil {
		return false
	}
	response, err := http.ReadResponse(bufio.NewReader(io.LimitReader(client, 4096)), nil)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 128))
	want := runseat.ServeRelayProofValue(ticketSHA256, exported)
	return err == nil && response.StatusCode == http.StatusOK && hmac.Equal(body, []byte(want))
}

func (h *serveRelayHub) keepIdle(conn net.Conn) {
	back := &idleBack{conn: conn, done: make(chan struct{})}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = conn.Close()
		return
	}
	var dropped *idleBack
	if len(h.idle) >= serveRelayIdleMax {
		dropped, h.idle = h.idle[0], h.idle[1:]
		dropped.claimed = true
	}
	h.idle = append(h.idle, back)
	h.mu.Unlock()
	if dropped != nil {
		_ = dropped.conn.Close()
	}
	select {
	case h.available <- struct{}{}:
	default:
	}
	go func() {
		one := make([]byte, 1)
		n, err := conn.Read(one)
		back.n, back.err = n, err
		h.mu.Lock()
		claimed := back.claimed
		if !claimed {
			h.idle = slices.DeleteFunc(h.idle, func(candidate *idleBack) bool { return candidate == back })
		}
		h.mu.Unlock()
		if !claimed {
			_ = conn.Close()
		}
		close(back.done)
	}()
}

func (h *serveRelayHub) claim() net.Conn {
	for {
		h.mu.Lock()
		if len(h.idle) == 0 || h.closed {
			h.mu.Unlock()
			return nil
		}
		back := h.idle[len(h.idle)-1]
		h.idle = h.idle[:len(h.idle)-1]
		back.claimed = true
		h.mu.Unlock()

		_ = back.conn.SetReadDeadline(time.Now())
		<-back.done
		var timeout net.Error
		if back.n > 0 || !errors.As(back.err, &timeout) || !timeout.Timeout() {
			_ = back.conn.Close()
			continue
		}
		_ = back.conn.SetReadDeadline(time.Time{})

		h.mu.Lock()
		remaining := len(h.idle) > 0
		h.mu.Unlock()
		if remaining {
			select {
			case h.available <- struct{}{}:
			default:
			}
		}
		return back.conn
	}
}

func (h *serveRelayHub) splice(client net.Conn, peeked []byte) {
	if h.clients.Add(1) > serveRelaySplicesMax {
		h.clients.Add(-1)
		_ = client.Close()
		return
	}
	defer h.clients.Add(-1)
	timer := time.NewTimer(serveRelayBackWait)
	defer timer.Stop()
	deadline := time.Now().Add(serveRelayBackWait)
	for {
		back := h.claim()
		if back == nil {
			select {
			case <-h.available:
				continue
			case <-timer.C:
				log.Printf("run %s serve relay %s: no back-connection for a client", h.relay.RunID, h.relay.RelayID)
				_ = client.Close()
				return
			}
		}
		first := make([]byte, 16<<10)
		_ = back.SetReadDeadline(deadline)
		n := 0
		_, err := back.Write(peeked)
		if err == nil {
			n, err = back.Read(first)
		}
		if n == 0 {
			_ = back.Close()
			var timeout net.Error
			if errors.As(err, &timeout) && timeout.Timeout() {
				_ = client.Close()
				return
			}
			continue
		}
		_ = back.SetReadDeadline(time.Time{})
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = back.Close()
			_ = client.Close()
			return
		}
		h.active[client], h.active[back] = struct{}{}, struct{}{}
		h.mu.Unlock()
		h.inbound.Add(int64(len(peeked)))
		h.outbound.Add(int64(n))
		done := make(chan struct{}, 2)
		go func() {
			copied, _ := io.Copy(back, client)
			h.inbound.Add(copied)
			_ = back.Close()
			done <- struct{}{}
		}()
		go func() {
			if _, err := client.Write(first[:n]); err == nil {
				copied, _ := io.Copy(client, back)
				h.outbound.Add(copied)
			}
			_ = client.Close()
			done <- struct{}{}
		}()
		<-done
		<-done
		h.mu.Lock()
		delete(h.active, client)
		delete(h.active, back)
		h.mu.Unlock()
		return
	}
}

func (h *serveRelayHub) close() {
	h.mu.Lock()
	h.closed = true
	for _, unregister := range h.names {
		unregister()
	}
	h.names = map[string]func(){}
	conns := []net.Conn{}
	for _, back := range h.idle {
		back.claimed = true
		conns = append(conns, back.conn)
	}
	h.idle = nil
	for conn := range h.active {
		conns = append(conns, conn)
	}
	h.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (h *RelayHandler) executeServe(ctx context.Context, relay runseat.Relay) (domain.Result, error) {
	passthrough, ok := h.server.(PassthroughServer)
	if !ok {
		return domain.Result{}, fmt.Errorf("serve relay %s: this Worker's listener does not route by server name", relay.RelayID)
	}
	hub := newServeRelayHub(relay, passthrough)
	defer hub.close()
	reporting, stopReporting := context.WithCancel(ctx)
	reported := make(chan struct{})
	runtimes := make(chan runcontrol.SeatEndpoint, 1)
	go func() { defer close(reported); reportRelayRuntime(reporting, runtimes, &relayHub{relay: relay}) }()
	defer func() {
		stopReporting()
		<-reported
	}()
	result := func() domain.Result {
		in, out := hub.inbound.Load(), hub.outbound.Load()
		log.Printf("run %s serve relay %s: %d bytes in, %d bytes out", relay.RunID, relay.RelayID, in, out)
		return domain.Result{BytesProcessed: in + out, Outputs: map[string]string{runseat.RelayResultBytes: strconv.FormatInt(in+out, 10)}}
	}
	for {
		expiresAt := relay.ExpiresAt
		if limit := h.now().Add(lanes.LaneMountMaxLifetime); expiresAt.After(limit) {
			expiresAt = limit
		}
		baseURL, fingerprint, unmount, err := h.server.Mount(runseat.ServeRelayMountPath, relay.RelayID, expiresAt, hub.back)
		if err != nil {
			return result(), fmt.Errorf("serve relay %s: mount serve-relays on the Worker's TLS listener: %w", relay.RelayID, err)
		}
		select {
		case <-runtimes:
		default:
		}
		runtimes <- runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: baseURL, TLSCertificateSHA256: fingerprint,
			ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano)}
		log.Printf("run %s serve relay %s: mounted at %s until %s", relay.RunID, relay.RelayID, baseURL, expiresAt.Format(time.RFC3339))
		if !expiresAt.Before(relay.ExpiresAt) {
			<-ctx.Done()
			unmount()
			return result(), nil
		}
		renew := time.NewTimer(max(time.Until(expiresAt.Add(-lanes.LaneMountMargin)), 0))
		select {
		case <-ctx.Done():
			renew.Stop()
			unmount()
			return result(), nil
		case <-renew.C:
		}
	}
}
