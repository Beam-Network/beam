package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

var relayPairWait = time.Duration(runcontrol.RelayPairWaitSeconds) * time.Second

type RelayHandler struct {
	server host.WorkspaceServer
	now    func() time.Time
}

func NewRelayHandler(server host.WorkspaceServer) *RelayHandler {
	return &RelayHandler{server: server, now: time.Now}
}

func (*RelayHandler) Kind() domain.Kind { return domain.KindRunRelay }

func (h *RelayHandler) Validate(spec domain.Spec) error {
	_, err := h.decode(spec)
	return err
}

func (h *RelayHandler) decode(spec domain.Spec) (runseat.Relay, error) {
	var relay runseat.Relay
	if err := json.Unmarshal(spec.Payload, &relay); err != nil {
		return relay, fmt.Errorf("decode run relay: %w", err)
	}
	if err := relay.Validate(h.now()); err != nil {
		return relay, err
	}
	if h.server == nil {
		return relay, errors.New("this Worker has no TLS listener to relay agents on")
	}
	return relay, nil
}

func (h *RelayHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	relay, err := h.decode(spec)
	if err != nil {
		return domain.Result{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, relay.ExpiresAt)
	defer cancel()
	if relay.Serve != nil {
		return h.executeServe(ctx, relay)
	}
	hub := newRelayHub(relay)
	defer hub.close()
	reporting, stopReporting := context.WithCancel(ctx)
	reported := make(chan struct{})
	runtimes := make(chan runcontrol.SeatEndpoint, 1)
	go func() { defer close(reported); reportRelayRuntime(reporting, runtimes, hub) }()
	defer func() {
		stopReporting()
		<-reported
	}()
	for {
		expiresAt := relay.ExpiresAt
		if limit := h.now().Add(lanes.LaneMountMaxLifetime); expiresAt.After(limit) {
			expiresAt = limit
		}

		baseURL, fingerprint, unmount, err := h.server.Mount(runseat.RelayMountPath, relay.RelayID, expiresAt, hub.serve)
		if err != nil {
			return h.result(hub), fmt.Errorf("run relay %s: mount run-relays/v1 on the Worker's TLS listener: %w", relay.RelayID, err)
		}
		runtime := runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: baseURL, TLSCertificateSHA256: fingerprint,
			ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano)}
		select {
		case <-runtimes:
		default:
		}
		runtimes <- runtime
		log.Printf("run %s relay %s: mounted at %s until %s", relay.RunID, relay.RelayID, baseURL, runtime.ExpiresAt)
		if !expiresAt.Before(relay.ExpiresAt) {
			<-ctx.Done()
			unmount()
			return h.result(hub), nil
		}
		renew := time.NewTimer(max(time.Until(expiresAt.Add(-lanes.LaneMountMargin)), 0))
		select {
		case <-ctx.Done():
			renew.Stop()
			unmount()
			return h.result(hub), nil
		case <-renew.C:
		}
	}
}

func (h *RelayHandler) result(hub *relayHub) domain.Result {
	relayed := hub.bytes.Load()
	log.Printf("run %s relay %s: %d bytes relayed", hub.relay.RunID, hub.relay.RelayID, relayed)
	outputs := map[string]string{runseat.RelayResultBytes: strconv.FormatInt(relayed, 10)}
	if usage := hub.usage(); usage != "" {
		outputs[runseat.RelayUsage] = usage
	}
	return domain.Result{BytesProcessed: relayed, Outputs: outputs}
}

func reportRelayRuntime(ctx context.Context, runtimes <-chan runcontrol.SeatEndpoint, hub *relayHub) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	encoded := ""
	for {
		select {
		case <-ctx.Done():
			return
		case runtime := <-runtimes:
			data, _ := json.Marshal(runtime)
			encoded = string(data)
		case <-ticker.C:
		}
		if encoded != "" {
			outputs := map[string]string{runseat.RelayProgressRuntime: encoded}

			if usage := hub.usage(); usage != "" {
				outputs[runseat.RelayUsage] = usage
			}
			workloadprogress.Report(ctx, outputs)
		}
	}
}

type relayHub struct {
	relay runseat.Relay
	bytes atomic.Int64

	directed [2]atomic.Int64
	started  atomic.Int64

	mu sync.Mutex

	waiting *relayConn

	spliced *relaySplice
	closed  bool
}

type relayConn struct {
	agent string
	conn  *lanes.UpgradedConn
	timer *time.Timer
}

type relaySplice struct {
	ends [2]*relayConn
	once sync.Once
}

func newRelayHub(relay runseat.Relay) *relayHub { return &relayHub{relay: relay} }

func (h *relayHub) agentOf(digest string) (string, bool) {
	for _, agent := range h.relay.Agents {
		if digest != "" && agent.TicketSHA256 == digest && time.Now().Before(agent.ExpiresAt) {
			return agent.AgentID, true
		}
	}
	return "", false
}

func (h *relayHub) serve(response http.ResponseWriter, request *http.Request, parts []string) {
	if len(parts) != 0 {
		http.NotFound(response, request)
		return
	}
	if !lanes.UpgradeRequested(response, request, runcontrol.RunRelayUpgrade) {
		return
	}
	agent, known := h.agentOf(lanes.BearerDigest(request))
	if !known {
		lanes.WriteLaneError(response, http.StatusUnauthorized, "relay_forbidden", "the request does not carry a relay ticket of this relay's agents")
		return
	}
	conn, err := lanes.SwitchProtocols(response, runcontrol.RunRelayUpgrade)
	if err != nil {
		log.Printf("run %s relay %s: upgrade the connection of agent %s: %v", h.relay.RunID, h.relay.RelayID, agent, err)
		return
	}
	h.join(&relayConn{agent: agent, conn: conn})
}

func (h *relayHub) join(incoming *relayConn) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = incoming.conn.Close()
		return
	}
	if splice := h.spliced; splice != nil && (splice.ends[0].agent == incoming.agent || splice.ends[1].agent == incoming.agent) {
		h.spliced = nil
		defer splice.end()
	}
	waiting := h.waiting
	h.waiting = nil
	switch {
	case waiting != nil && waiting.agent == incoming.agent:
		waiting.timer.Stop()
		defer waiting.conn.Close()
	case waiting != nil:

		waiting.timer.Stop()
		splice := &relaySplice{ends: [2]*relayConn{waiting, incoming}}
		h.spliced = splice
		h.mu.Unlock()
		h.started.CompareAndSwap(0, time.Now().UnixNano())
		log.Printf("run %s relay %s: agents %s and %s spliced", h.relay.RunID, h.relay.RelayID, waiting.agent, incoming.agent)
		go h.copy(splice, 0)
		go h.copy(splice, 1)
		return
	}
	h.waiting = incoming
	incoming.timer = time.AfterFunc(relayPairWait, func() {
		h.mu.Lock()
		expired := h.waiting == incoming
		if expired {
			h.waiting = nil
		}
		h.mu.Unlock()
		if expired {
			log.Printf("run %s relay %s: agent %s waited %s for the other agent", h.relay.RunID, h.relay.RelayID, incoming.agent, relayPairWait)
			_ = incoming.conn.Close()
		}
	})
	h.mu.Unlock()
}

func (h *relayHub) copy(splice *relaySplice, from int) {
	direction := 0
	if len(h.relay.Agents) == 2 && splice.ends[from].agent == h.relay.Agents[1].AgentID {
		direction = 1
	}
	_, _ = io.Copy(relayCounter{writer: splice.ends[1-from].conn, bytes: &h.bytes, directed: &h.directed[direction]}, splice.ends[from].conn)
	h.mu.Lock()
	if h.spliced == splice {
		h.spliced = nil
	}
	h.mu.Unlock()
	splice.end()
}

type relayCounter struct {
	writer   io.Writer
	bytes    *atomic.Int64
	directed *atomic.Int64
}

func (c relayCounter) Write(p []byte) (int, error) {
	written, err := c.writer.Write(p)
	c.bytes.Add(int64(written))
	if c.directed != nil {
		c.directed.Add(int64(written))
	}
	return written, err
}

func (h *relayHub) usage() string {
	started := h.started.Load()
	if started == 0 {
		return ""
	}
	data, _ := json.Marshal(runseat.RelayUsageReport{StartedAt: time.Unix(0, started).UTC(),
		Bytes: [2]int64{h.directed[0].Load(), h.directed[1].Load()}})
	return string(data)
}

func (s *relaySplice) end() {
	s.once.Do(func() {
		_ = s.ends[0].conn.Close()
		_ = s.ends[1].conn.Close()
	})
}

func (h *relayHub) close() {
	h.mu.Lock()
	h.closed = true
	waiting, splice := h.waiting, h.spliced
	h.waiting, h.spliced = nil, nil
	h.mu.Unlock()
	if waiting != nil {
		waiting.timer.Stop()
		_ = waiting.conn.Close()
	}
	if splice != nil {
		splice.end()
	}
}
