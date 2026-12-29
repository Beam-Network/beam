package runs

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

var relayUsageInterval = 30 * time.Second

type relayRoute struct {
	relayID string

	seats    [2]string
	attempts map[string]string
	url      string
	cert     string
	expires  string

	tokens map[string]string
}

func (r *RunConnector) handleRelayRoute(ctx context.Context, route *runcontrol.RelayRoute) runcontrol.RelayRouteAck {
	id := route.MessageID
	relayID := route.RelayID
	ack := runcontrol.RelayRouteAck{AckHeader: runcontrol.AckHeader{Type: "relay_route_ack", SchemaVersion: runcontrol.RunOrchSchemaVersion,
		AckedMessageID: &id, Accepted: true}, RelayID: &relayID}
	r.mu.Lock()
	seat, held := r.seats[runSeatKey(route.RunID, route.SeatID)]
	if !held || seat.attemptID != route.AttemptID {
		r.mu.Unlock()
		detail := "the route's seat is not held here for its attempt"
		ack.Accepted, ack.Error = false, &runcontrol.Failure{Code: "run_not_found", Detail: &detail}
		return ack
	}
	seats := [2]string{route.SeatID, route.Peer.SeatID}
	if seats[1] < seats[0] {
		seats = [2]string{seats[1], seats[0]}
	}
	routes := r.relayRoutes[route.RunID]
	if routes == nil {
		routes = map[[2]string]*relayRoute{}
		r.relayRoutes[route.RunID] = routes
	}
	known := routes[seats]
	url := relayURL(route.Runtime.BaseURL, route.RelayID)
	if known == nil || known.relayID != route.RelayID || known.url != url || known.cert != route.Runtime.TLSCertificateSHA256 {

		known = &relayRoute{relayID: route.RelayID, seats: seats, url: url, attempts: map[string]string{route.SeatID: route.AttemptID, route.Peer.SeatID: route.Peer.AttemptID},
			cert: route.Runtime.TLSCertificateSHA256, expires: route.Runtime.ExpiresAt, tokens: map[string]string{}}
		routes[seats] = known
	} else if known.tokens[route.SeatID] == route.Ticket.Token {

		r.mu.Unlock()
		return ack
	}
	known.tokens[route.SeatID] = route.Ticket.Token
	r.mu.Unlock()
	log.Printf("run %s: seat %s reaches seat %s through relay %s", route.RunID, route.SeatID, route.Peer.SeatID, route.RelayID)
	r.goSafe("relay_route", func() {
		if err := r.updateExchange(context.WithoutCancel(ctx), route.RunID); err != nil {
			log.Printf("run %s circuit with relay %s: %v", route.RunID, route.RelayID, err)
		}
	})
	return ack
}

func relayURL(baseURL, relayID string) string {
	return strings.TrimRight(baseURL, "/") + "/v1/" + runseat.RelayMountPath + "/" + relayID
}

func (r *RunConnector) planRelaysLocked(runID string, peers []circuit.Peer, cross *exchangeCross) []circuit.PlanRelay {
	nodes := map[string]circuit.Peer{}
	for _, peer := range peers {
		nodes[peer.WorkerID] = peer
	}

	foreign := map[string]exchangeCrossPeer{}
	if cross != nil {
		for _, peer := range cross.Peers {
			foreign[peer.SeatID] = peer
		}
	}
	relays := []circuit.PlanRelay{}

	routes := slices.SortedFunc(maps.Values(r.relayRoutes[runID]), func(a, b *relayRoute) int { return strings.Compare(a.relayID, b.relayID) })
	for _, route := range routes {
		var ends [2]circuit.Peer
		tokens := map[string]string{}
		ok, local := true, 0
		for index, seatID := range route.seats {
			seat, held := r.seats[runSeatKey(runID, seatID)]
			peer, inCircuit := circuit.Peer{}, false
			if held {
				peer, inCircuit = nodes[seat.workerID]
				if !held || seat.attemptID != route.attempts[seatID] || !inCircuit || !peer.DialOnly() || route.tokens[seatID] == "" ||
					!r.workerLists(seat.workerID, runseat.CircuitRelayCapability) {
					ok = false
					break
				}
				tokens[peer.NodeID] = route.tokens[seatID]
				local++
			} else {
				other, crossing := foreign[seatID]
				if crossing {
					peer, inCircuit = nodes[other.WorkerID]
				}
				if !crossing || other.AttemptID != route.attempts[seatID] || !inCircuit || !peer.DialOnly() {
					ok = false
					break
				}
			}
			ends[index] = peer
		}
		if !ok || local == 0 || ends[0].NodeID == ends[1].NodeID {
			continue
		}
		relay := circuit.PlanRelay{RelayID: route.relayID, URL: route.url, CertSHA256: route.cert, Tokens: tokens}
		relay.Nodes = [2]string{ends[0].NodeID, ends[1].NodeID}
		if relay.Nodes[1] < relay.Nodes[0] {
			relay.Nodes = [2]string{relay.Nodes[1], relay.Nodes[0]}
		}
		if slices.ContainsFunc(relays, func(other circuit.PlanRelay) bool { return other.Nodes == relay.Nodes }) {
			continue
		}
		relays = append(relays, relay)
	}
	slices.SortFunc(relays, func(a, b circuit.PlanRelay) int { return strings.Compare(a.RelayID, b.RelayID) })
	return relays
}

func (r *RunConnector) workerLists(workerID, capability string) bool {
	observation, ok := r.registry.Observation(workerID)
	return ok && slices.Contains(observation.Capabilities, capability)
}

func (r *RunConnector) circuitRelays() bool {
	if r == nil || r.registry == nil {
		return false
	}
	now, seats := time.Now(), 0
	for _, observation := range r.registry.Observations() {
		if observation.Status != "active" || now.Sub(observation.ObservedAt) > actionWorkerMaxAge ||
			!slices.Contains(observation.Capabilities, runseat.Capability) {
			continue
		}
		if !slices.Contains(observation.Capabilities, runseat.CircuitRelayCapability) {
			return false
		}
		seats++
	}
	return seats > 0
}

func (r *RunConnector) circuitCross() bool {
	if r == nil || r.registry == nil {
		return false
	}
	now, seats := time.Now(), 0
	for _, observation := range r.registry.Observations() {
		if observation.Status != "active" || now.Sub(observation.ObservedAt) > actionWorkerMaxAge ||
			!slices.Contains(observation.Capabilities, runseat.Capability) {
			continue
		}
		if !slices.Contains(observation.Capabilities, runseat.CircuitCrossCapability) {
			return false
		}
		seats++
	}
	return seats > 0
}

func relayUsageOf(outputs map[string]string) (runseat.RelayUsageReport, bool) {
	var usage runseat.RelayUsageReport
	encoded := outputs[runseat.RelayUsage]
	if encoded == "" || json.Unmarshal([]byte(encoded), &usage) != nil || usage.StartedAt.IsZero() {
		return usage, false
	}
	return usage, true
}

func (r *RunConnector) sendRelayUsage(runID, relayID string, usage runseat.RelayUsageReport, ended *time.Time) {
	attempts := 1
	if ended != nil {
		attempts = 5
	}
	message := runcontrol.RelayUsage{Header: runHeader("relay_usage"), RunID: runID, RelayID: relayID,
		StartedAt: timestamp(usage.StartedAt), Bytes: [2]uint64{uint64(max(usage.Bytes[0], 0)), uint64(max(usage.Bytes[1], 0))}}
	if ended != nil {
		text := timestamp(*ended)
		message.EndedAt = &text
	}
	for attempt := 0; attempt < attempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), actionAckDeadline+5*time.Second)
		value, err := r.request(ctx, "relay_usage", message)
		cancel()
		if err == nil {
			if ack := value.(*runcontrol.RelayUsageAck); !ack.Accepted {
				log.Printf("relay_usage of %s refused: %s", relayID, ack.Error.Code)
			}
			return
		}
		log.Printf("send relay_usage of %s: %v", relayID, err)
		time.Sleep(relayRuntimeRetry)
	}
}
