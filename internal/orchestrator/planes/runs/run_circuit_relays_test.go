//go:build unix

package runs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func workerRelayOffer(relayID string) *runcontrol.RelayOffer {
	offer := relayOffer(relayID)
	expires := offer.ExpiresAt
	offer.Agents = nil
	offer.Workers = []runcontrol.RelayWorkerEnd{
		{SeatID: "seat_a", AttemptID: "att_a", Hotkey: "hotkey", Ticket: runcontrol.ServeTicket{TicketID: "rt-a", SHA256: tlsLikeDigest("a"), ExpiresAt: expires}},
		{SeatID: "seat_b", AttemptID: "att_b", Hotkey: "hotkey", Ticket: runcontrol.ServeTicket{TicketID: "rt-b", SHA256: tlsLikeDigest("b"), ExpiresAt: expires}},
	}
	return offer
}

func TestWorkerRelayOfferRunsOnACircuitRelayWorker(t *testing.T) {
	older := []string{runseat.Capability, runseat.RelayCapability}
	current := []string{runseat.Capability, runseat.RelayCapability, runseat.CircuitRelayCapability}
	run, transport := relayConnector(t, map[string][]string{"worker_a": older, "worker_b": current})
	run.handleRelayOffer(context.Background(), workerRelayOffer("rl_workers"))
	if len(transport.offered) != 1 || transport.workers[0] != "worker_b" {
		t.Fatalf("a Worker pair's relay on %v: it reports usage, so only on a circuit.relay Worker", transport.workers)
	}
	var payload runseat.Relay
	if err := json.Unmarshal(transport.offered[0].Payload, &payload); err != nil || payload.Validate(time.Now()) != nil ||
		payload.Agents[0].AgentID != "seat_a" || payload.Agents[1].TicketSHA256 != tlsLikeDigest("b") {
		t.Fatalf("relay payload %+v (%v)", payload, err)
	}
	run.mu.Lock()
	relay := run.relays["rl_workers"]
	run.mu.Unlock()
	if relay == nil || !relay.workerPair || !payload.Workers {
		t.Fatalf("the relay is not kept as a Worker pair's: %+v", relay)
	}
}

func TestRelayRouteNamesTheRelayInTheRunCircuit(t *testing.T) {
	now := time.Now().UTC()
	run := linkConnector(t, now, false, false, false)
	for _, workerID := range []string{"worker_home1", "worker_home2"} {
		setWorker(t, run, now, workerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitRelayCapability)
		})
	}
	run.mu.Lock()
	run.seats[runSeatKey("drun_r3", "seat_a")] = &runSeat{runID: "drun_r3", seatID: "seat_a", attemptID: "att_a", workerID: "worker_home1"}
	run.seats[runSeatKey("drun_r3", "seat_b")] = &runSeat{runID: "drun_r3", seatID: "seat_b", attemptID: "att_b", workerID: "worker_home2"}
	run.mu.Unlock()
	runtime := runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://203.0.113.10:7443", TLSCertificateSHA256: tlsLikeDigest("d"),
		ExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)}
	route := func(seat, attempt, peer, peerAttempt, token string) *runcontrol.RelayRoute {
		return &runcontrol.RelayRoute{Header: runcontrol.Header{Type: "relay_route", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "rt_" + seat},
			RunID: "drun_r3", RelayID: "rl_pair", SeatID: seat, AttemptID: attempt,
			Peer:    runcontrol.RelayPeer{SeatID: peer, AttemptID: peerAttempt, Hotkey: "hotkey"},
			Runtime: runtime, Ticket: runcontrol.LaneTicketGrant{TicketID: "rt-" + seat, Token: token, ExpiresAt: runtime.ExpiresAt}}
	}
	tokenA, tokenB := strings.Repeat("a", 43), strings.Repeat("b", 43)
	if ack := run.handleRelayRoute(context.Background(), route("seat_a", "att_a", "seat_b", "att_b", tokenA)); !ack.Accepted {
		t.Fatalf("route of a held seat refused: %+v", ack.Error)
	}
	if ack := run.handleRelayRoute(context.Background(), route("seat_x", "att_x", "seat_b", "att_b", tokenA)); ack.Accepted {
		t.Fatal("route of a seat not held here accepted")
	}
	peers := []circuit.Peer{{WorkerID: "worker_home1", NodeID: "node_worker_home1"}, {WorkerID: "worker_home2", NodeID: "node_worker_home2"}}
	run.mu.Lock()
	relays := run.planRelaysLocked("drun_r3", peers, nil)
	run.mu.Unlock()
	if len(relays) != 0 {
		t.Fatalf("a relay with one end's ticket only: %+v", relays)
	}
	run.handleRelayRoute(context.Background(), route("seat_b", "att_b", "seat_a", "att_a", tokenB))
	run.mu.Lock()
	relays = run.planRelaysLocked("drun_r3", peers, nil)
	withEndpoint := run.planRelaysLocked("drun_r3", []circuit.Peer{peers[0], {WorkerID: "worker_home2", NodeID: "node_worker_home2", Endpoint: "203.0.113.11:7443"}}, nil)
	run.mu.Unlock()
	if len(relays) != 1 || relays[0].URL != "https://203.0.113.10:7443/v1/run-relays/rl_pair" || relays[0].Tokens["node_worker_home1"] != tokenA ||
		relays[0].Tokens["node_worker_home2"] != tokenB || relays[0].Nodes != [2]string{"node_worker_home1", "node_worker_home2"} {
		t.Fatalf("the circuit's relay: %+v", relays)
	}
	if len(withEndpoint) != 0 {
		t.Fatal("a relay between Workers one of which has an endpoint (reverse dial joins them)")
	}
	plan := circuit.Plan{CircuitID: "xch", WorkloadID: "xch", PlanVersion: 1, Token: strings.Repeat("t", 43), ExpiresAt: now.Add(time.Hour), Peers: []circuit.Peer{
		{WorkerID: "worker_home1", NodeID: "node_worker_home1"}, {WorkerID: "worker_home2", NodeID: "node_worker_home2"}}, Relays: relays}
	if err := plan.Validate(now); err != nil {
		t.Fatalf("the plan with its relay: %v", err)
	}
}
