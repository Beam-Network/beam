package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/localauth"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const maxRequestBytes = 1 << 20

const maxLaneStreamsBytes = 2 << 20

const maxLaneAuditBytes = 1 << 20

type Server struct {
	identity     domain.Identity
	capabilities []string
	engine       *runtime.Engine
	governor     *resources.Governor
	store        runtime.Store
	token        string
	circuits     *circuit.Service
	serveMounts  ServeMounts
	lanes        Lanes
	planes       Planes
	presence     presenceCodes
}

type ServeMounts interface {
	MountServe(ctx context.Context, mount runseat.ServeMount) (runseat.ServeMountReply, error)
	UnmountServe(ctx context.Context, seatID, attemptID string) error
}

type Lanes interface {
	AttachLanes(ctx context.Context, attach runseat.LaneAttach) error
	ApplyLanes(ctx context.Context, streams runseat.LaneStreams) error
	MountLanes(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneMount, error)
	LaneState(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneState, error)
	DetachLanes(ctx context.Context, seat runseat.LaneSeat) (runseat.LaneState, error)
	ExportState(ctx context.Context, handoff runseat.LaneHandoff) (string, error)
	ImportState(ctx context.Context, handoff runseat.LaneHandoff) error
	ExportAudit(ctx context.Context, audit runseat.LaneAudit) (runseat.LaneAuditExported, error)
}

func (s *Server) AttachCircuits(service *circuit.Service) { s.circuits = service }

func (s *Server) AttachLanes(lanes Lanes) { s.lanes = lanes }

func (s *Server) AttachServeMounts(mounts ServeMounts) { s.serveMounts = mounts }

func New(identity domain.Identity, capabilities []string, engine *runtime.Engine, governor *resources.Governor, store runtime.Store, token string) (*Server, error) {
	if err := identity.Validate(); err != nil {
		return nil, err
	}
	if engine == nil || governor == nil || store == nil {
		return nil, errors.New("engine, governor, and store are required")
	}
	return &Server{identity: identity, capabilities: capabilities, engine: engine, governor: governor, store: store, token: token,
		presence: presenceCodes{now: time.Now}}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("POST /v1/workloads/offers", s.offer)
	mux.HandleFunc("POST /v1/workloads/commits", s.commit)
	mux.HandleFunc("POST /v1/workloads/cancel", s.cancel)
	mux.HandleFunc("GET /v1/workloads", s.workloads)
	mux.HandleFunc("GET /v1/circuits", s.circuitPlans)
	mux.HandleFunc("POST /v1/circuits/dial", s.dialCircuit)
	mux.HandleFunc("POST /v1/circuits/accept", s.acceptCircuit)
	mux.HandleFunc("GET /v1/circuits/link-rule", s.circuitLinkRule)
	mux.HandleFunc("POST /v1/serve-mounts", s.mountServe)
	mux.HandleFunc("DELETE /v1/serve-mounts/{seat}", s.unmountServe)
	mux.HandleFunc("POST /v1/run-lanes/{call}", s.runLanes)
	mux.HandleFunc("GET /v1/worker/planes", s.planeStatuses)
	mux.HandleFunc("POST /v1/worker/planes/{name}/{operation}", s.operatePlane)
	mux.HandleFunc("POST /v1/human-verification/code", s.humanVerificationCode)
	return localauth.Require(s.token, mux)
}

type circuitSummary struct {
	CircuitID   string         `json:"circuit_id"`
	WorkloadID  string         `json:"workload_id"`
	PlanVersion uint64         `json:"plan_version"`
	Peers       []circuit.Peer `json:"peers"`
	ExpiresAt   string         `json:"expires_at"`
}

func (s *Server) circuitPlans(response http.ResponseWriter, _ *http.Request) {
	if s.circuits == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "circuits are disabled"})
		return
	}
	plans := s.circuits.Plans()
	sort.Slice(plans, func(i, j int) bool { return plans[i].CircuitID < plans[j].CircuitID })
	summaries := make([]circuitSummary, 0, len(plans))
	for _, plan := range plans {
		summaries = append(summaries, circuitSummary{
			CircuitID: plan.CircuitID, WorkloadID: plan.WorkloadID, PlanVersion: plan.PlanVersion,
			Peers: plan.Peers, ExpiresAt: plan.ExpiresAt.UTC().Format(time.RFC3339Nano),
		})
	}
	writeJSON(response, http.StatusOK, summaries)
}

func (s *Server) dialCircuit(response http.ResponseWriter, request *http.Request) {
	if s.circuits == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "circuits are disabled"})
		return
	}
	metadata, err := decodeCircuitMetadata(request.URL.Query().Get("metadata"))
	if err != nil {
		writeError(response, http.StatusBadRequest, err)
		return
	}
	connection, err := s.circuits.DialWithFailover(request.Context(), request.URL.Query().Get("circuit_id"),
		request.URL.Query().Get("peer_node_id"), request.URL.Query()["standby_node_id"], circuit.OpenRequest{
			ChannelID: request.URL.Query().Get("channel_id"), Protocol: request.URL.Query().Get("protocol"), Metadata: metadata,
		})
	if err != nil {
		writeError(response, http.StatusBadGateway, err)
		return
	}
	s.upgradeCircuit(response, connection)
}

func (s *Server) acceptCircuit(response http.ResponseWriter, request *http.Request) {
	if s.circuits == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "circuits are disabled"})
		return
	}
	protocol := request.URL.Query().Get("protocol")
	workloadID := request.URL.Query().Get("workload_id")
	connection, err := s.circuits.AcceptFor(request.Context(), protocol, workloadID)
	if err != nil {
		writeError(response, http.StatusServiceUnavailable, err)
		return
	}
	s.upgradeCircuit(response, connection)
}

const (
	LinkRuleDial       = "dial"
	LinkRuleWait       = "wait"
	LinkRuleNeedsRelay = "needs_relay"
)

type LinkRuleReply struct {
	Rule  string `json:"rule"`
	Known bool   `json:"known"`
}

func LinkRuleName(rule circuit.LinkRule) string {
	switch rule {
	case circuit.LinkWait:
		return LinkRuleWait
	case circuit.LinkNeedsRelay:
		return LinkRuleNeedsRelay
	default:
		return LinkRuleDial
	}
}

func ParseLinkRule(name string) (circuit.LinkRule, bool) {
	switch name {
	case LinkRuleDial:
		return circuit.LinkDial, true
	case LinkRuleWait:
		return circuit.LinkWait, true
	case LinkRuleNeedsRelay:
		return circuit.LinkNeedsRelay, true
	}
	return circuit.LinkDial, false
}

func (s *Server) circuitLinkRule(response http.ResponseWriter, request *http.Request) {
	if s.circuits == nil {
		writeJSON(response, http.StatusNotImplemented, map[string]string{"error": "circuits are disabled"})
		return
	}
	circuitID, peer := request.URL.Query().Get("circuit_id"), request.URL.Query().Get("peer_node_id")
	if circuitID == "" || peer == "" {
		writeError(response, http.StatusBadRequest, errors.New("circuit_id and peer_node_id are required"))
		return
	}
	rule, known := s.circuits.LinkRule(circuitID, peer)
	writeJSON(response, http.StatusOK, LinkRuleReply{Rule: LinkRuleName(rule), Known: known})
}

func (s *Server) upgradeCircuit(response http.ResponseWriter, connection *circuit.Conn) {
	hijacker, ok := response.(http.Hijacker)
	if !ok {
		_ = connection.Close()
		writeJSON(response, http.StatusInternalServerError, map[string]string{"error": "HTTP transport does not support connection upgrade"})
		return
	}
	ownerConnection, buffer, err := hijacker.Hijack()
	if err != nil {
		_ = connection.Close()
		return
	}
	descriptor, _ := json.Marshal(map[string]any{
		"circuit_id": connection.CircuitID, "workload_id": connection.WorkloadID,
		"peer": connection.Peer, "channel_id": connection.ChannelID,
		"protocol": connection.Protocol, "metadata": connection.Metadata,
	})
	_, err = fmt.Fprintf(buffer, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: beam-circuit\r\nX-Beam-Circuit: %s\r\n\r\n",
		base64.RawURLEncoding.EncodeToString(descriptor))
	if err == nil {
		err = buffer.Flush()
	}
	if err != nil {
		_ = ownerConnection.Close()
		_ = connection.Close()
		return
	}
	go bridgeConnections(&bufferedConnection{Conn: ownerConnection, reader: buffer.Reader}, connection)
}

type bufferedConnection struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConnection) Read(destination []byte) (int, error) {
	return c.reader.Read(destination)
}

func decodeCircuitMetadata(encoded string) (map[string]string, error) {
	if encoded == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(data) > 64<<10 {
		return nil, errors.New("metadata must be bounded base64url JSON")
	}
	var metadata map[string]string
	if err := json.Unmarshal(data, &metadata); err != nil {
		return nil, errors.New("metadata must be a JSON string map")
	}
	return metadata, nil
}

func bridgeConnections(left, right net.Conn) {
	closeBoth := func() {
		_ = left.Close()
		_ = right.Close()
	}
	go func() {
		_, _ = io.Copy(left, right)
		closeBoth()
	}()
	_, _ = io.Copy(right, left)
	closeBoth()
}

func (s *Server) mountServe(response http.ResponseWriter, request *http.Request) {
	if s.serveMounts == nil {
		writeError(response, http.StatusServiceUnavailable, errors.New("this Worker serves no serve seats"))
		return
	}
	var mount runseat.ServeMount
	if err := decodeJSON(request, &mount); err != nil {
		writeError(response, http.StatusBadRequest, err)
		return
	}
	reply, err := s.serveMounts.MountServe(request.Context(), mount)
	if err != nil {
		writeError(response, http.StatusUnprocessableEntity, err)
		return
	}
	writeJSON(response, http.StatusOK, reply)
}

func (s *Server) unmountServe(response http.ResponseWriter, request *http.Request) {
	if s.serveMounts == nil {
		writeError(response, http.StatusServiceUnavailable, errors.New("this Worker serves no serve seats"))
		return
	}
	if err := s.serveMounts.UnmountServe(request.Context(), request.PathValue("seat"), request.URL.Query().Get("attempt_id")); err != nil {
		writeError(response, http.StatusConflict, err)
		return
	}
	writeJSON(response, http.StatusOK, map[string]string{"status": "unmounted"})
}

func (s *Server) runLanes(response http.ResponseWriter, request *http.Request) {
	if s.lanes == nil {
		writeError(response, http.StatusServiceUnavailable, errors.New("this Worker serves no seat sockets"))
		return
	}
	ctx := request.Context()
	switch request.PathValue("call") {
	case "attach":
		var attach runseat.LaneAttach
		if err := decodeJSON(request, &attach); err != nil {
			writeError(response, http.StatusBadRequest, err)
			return
		}
		if err := s.lanes.AttachLanes(ctx, attach); err != nil {
			writeError(response, http.StatusUnprocessableEntity, err)
			return
		}
		writeJSON(response, http.StatusOK, map[string]string{"status": "attached"})
	case "streams":
		var streams runseat.LaneStreams
		if err := decodeJSONBounded(request, &streams, maxLaneStreamsBytes); err != nil {
			writeError(response, http.StatusBadRequest, err)
			return
		}
		if err := s.lanes.ApplyLanes(ctx, streams); err != nil {
			writeError(response, http.StatusUnprocessableEntity, err)
			return
		}
		writeJSON(response, http.StatusOK, map[string]string{"status": "applied"})
	case "mount":
		var seat runseat.LaneSeat
		if err := decodeJSON(request, &seat); err != nil {
			writeError(response, http.StatusBadRequest, err)
			return
		}
		mounted, err := s.lanes.MountLanes(ctx, seat)
		if err != nil {
			writeError(response, http.StatusConflict, err)
			return
		}
		writeJSON(response, http.StatusOK, mounted)
	case "state", "detach":
		var seat runseat.LaneSeat
		if err := decodeJSON(request, &seat); err != nil {
			writeError(response, http.StatusBadRequest, err)
			return
		}
		call := s.lanes.LaneState
		if request.PathValue("call") == "detach" {
			call = s.lanes.DetachLanes
		}
		reply, err := call(ctx, seat)
		if err != nil {
			writeError(response, http.StatusConflict, err)
			return
		}
		writeJSON(response, http.StatusOK, reply)
	case "export", "import":
		var handoff runseat.LaneHandoff
		if err := decodeJSON(request, &handoff); err != nil {
			writeError(response, http.StatusBadRequest, err)
			return
		}
		var exported runseat.LaneExported
		var err error
		if request.PathValue("call") == "export" {
			exported.Path, err = s.lanes.ExportState(ctx, handoff)
		} else {
			err = s.lanes.ImportState(ctx, handoff)
		}
		if err != nil {
			writeError(response, http.StatusConflict, err)
			return
		}
		writeJSON(response, http.StatusOK, exported)
	case "audit":
		var audit runseat.LaneAudit
		if err := decodeJSONBounded(request, &audit, maxLaneAuditBytes); err != nil {
			writeError(response, http.StatusBadRequest, err)
			return
		}
		exported, err := s.lanes.ExportAudit(ctx, audit)
		if err != nil {
			writeError(response, http.StatusConflict, err)
			return
		}
		writeJSON(response, http.StatusOK, exported)
	default:
		writeError(response, http.StatusNotFound, errors.New("unknown run-lanes call"))
	}
}

func (s *Server) health(response http.ResponseWriter, _ *http.Request) {
	writeJSON(response, http.StatusOK, map[string]string{"status": "ok", "worker_id": s.identity.WorkerID})
}

func (s *Server) status(response http.ResponseWriter, _ *http.Request) {
	writeJSON(response, http.StatusOK, map[string]any{
		"identity": s.identity, "capabilities": s.capabilities,
		"resources": s.governor.Snapshot(), "workloads": len(s.store.List()),
	})
}

func (s *Server) offer(response http.ResponseWriter, request *http.Request) {
	var spec domain.Spec
	if err := decodeJSON(request, &spec); err != nil {
		writeError(response, http.StatusBadRequest, err)
		return
	}
	decision, err := s.engine.Offer(request.Context(), spec)
	if err != nil {
		writeJSON(response, http.StatusUnprocessableEntity, decision)
		return
	}
	writeJSON(response, http.StatusAccepted, decision)
}

func (s *Server) commit(response http.ResponseWriter, request *http.Request) {
	var commit domain.Commit
	if err := decodeJSON(request, &commit); err != nil {
		writeError(response, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.Commit(request.Context(), commit); err != nil {
		writeError(response, http.StatusConflict, err)
		return
	}
	writeJSON(response, http.StatusAccepted, map[string]string{"status": "committed", "workload_key": commit.Key()})
}

func (s *Server) cancel(response http.ResponseWriter, request *http.Request) {
	var input struct {
		WorkloadID string `json:"workload_id"`
		AttemptID  string `json:"attempt_id"`
	}
	if err := decodeJSON(request, &input); err != nil {
		writeError(response, http.StatusBadRequest, err)
		return
	}
	key := input.WorkloadID + "/" + input.AttemptID
	if err := s.engine.Cancel(key); err != nil {
		writeError(response, http.StatusConflict, err)
		return
	}
	writeJSON(response, http.StatusOK, map[string]string{"status": "cancellation_requested", "workload_key": key})
}

type workloadSummary struct {
	WorkloadID  string             `json:"workload_id"`
	AttemptID   string             `json:"attempt_id"`
	Kind        domain.Kind        `json:"kind"`
	State       domain.State       `json:"state"`
	Reason      string             `json:"reason,omitempty"`
	PlanVersion uint64             `json:"plan_version,omitempty"`
	Progress    *domain.Progress   `json:"progress,omitempty"`
	Checkpoint  *domain.Checkpoint `json:"checkpoint,omitempty"`
}

func (s *Server) workloads(response http.ResponseWriter, _ *http.Request) {
	records := s.store.List()
	summaries := make([]workloadSummary, 0, len(records))
	for _, record := range records {
		summaries = append(summaries, workloadSummary{
			WorkloadID: record.Spec.WorkloadID, AttemptID: record.Spec.AttemptID,
			Kind: record.Spec.Kind, State: record.State, Reason: record.Reason,
			PlanVersion: record.PlanVersion, Progress: record.Progress,
			Checkpoint: record.Checkpoint,
		})
	}
	writeJSON(response, http.StatusOK, summaries)
}

func decodeJSON(request *http.Request, destination any) error {
	return decodeJSONBounded(request, destination, maxRequestBytes)
}

func decodeJSONBounded(request *http.Request, destination any, bound int64) error {
	defer request.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(request.Body, bound))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("invalid JSON request: %w", err)
	}
	return nil
}

func writeError(response http.ResponseWriter, status int, err error) {
	writeJSON(response, status, map[string]string{"error": err.Error()})
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(value)
}
