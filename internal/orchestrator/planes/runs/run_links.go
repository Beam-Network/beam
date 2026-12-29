package runs

import (
	"crypto/ed25519"
	"fmt"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/reachability"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const pairUnreachable = "pair_unreachable"

func circuitLinked(a, b string, reverse bool) bool {
	aDirect, bDirect := a == actionrun.ReachabilityDirect, b == actionrun.ReachabilityDirect
	return (aDirect && bDirect) || (reverse && (aDirect || bDirect))
}

func circuitLinkedVia(a, b string, reverse, relays bool) bool {
	return circuitLinked(a, b, reverse) || (relays && a != actionrun.ReachabilityDirect && b != actionrun.ReachabilityDirect)
}

func (r *RunConnector) reverseDial() bool {
	if r == nil || r.registry == nil {
		return false
	}
	now, seats := time.Now(), 0
	for _, observation := range r.registry.Observations() {
		if observation.Status != "active" || now.Sub(observation.ObservedAt) > actionWorkerMaxAge ||
			!slices.Contains(observation.Capabilities, runseat.Capability) {
			continue
		}
		if !slices.Contains(observation.Capabilities, runseat.CircuitReverseCapability) {
			return false
		}
		seats++
	}
	return seats > 0
}

func (r *RunConnector) reverseDialPeersLocked(peers []circuit.Peer, cross bool) ([]circuit.Peer, int) {
	observations := map[string]orchestrator.WorkerObservation{}
	for _, peer := range peers {
		if observation, ok := r.registry.Observation(peer.WorkerID); ok {
			observations[peer.WorkerID] = observation
		}
	}
	reverse := func(peer circuit.Peer) bool {
		observation, ok := observations[peer.WorkerID]
		return ok && slices.Contains(observation.Capabilities, runseat.CircuitReverseCapability)
	}

	olderWithEndpoint := cross || slices.ContainsFunc(peers, func(peer circuit.Peer) bool { return !peer.DialOnly() && !reverse(peer) })
	if olderWithEndpoint {

		for index, peer := range peers {
			if observation, ok := observations[peer.WorkerID]; ok && peer.DialOnly() && observation.CircuitEndpoint != "" {
				peers[index].Endpoint = observation.CircuitEndpoint
			}
		}
	}
	before := len(peers)
	peers = slices.DeleteFunc(peers, func(peer circuit.Peer) bool { return peer.DialOnly() && (olderWithEndpoint || !reverse(peer)) })
	return peers, before - len(peers)
}

func planEndpoint(observation orchestrator.WorkerObservation, seats []*runSeat, keep bool) string {
	if keep || observation.CircuitEndpoint == "" {
		return observation.CircuitEndpoint
	}
	for _, seat := range seats {
		if seat.reportedClass == "" || seat.reportedClass == actionrun.ReachabilityDirect {
			return observation.CircuitEndpoint
		}
	}
	return ""
}

type offerLinks struct {
	r       *RunConnector
	reverse bool

	relays bool

	strict bool

	exchange bool

	held    []string
	classes map[string]string
}

func (r *RunConnector) offerLinksLocked(offer *runcontrol.SeatOffer) *offerLinks {
	if r.reachability == nil || r.reachabilityAccepted == nil || !r.reachabilityAccepted() {
		return nil
	}
	if offer.Streams == nil {
		return r.exchangeLinksLocked(offer)
	}
	var held []string
	if offer.Serve == nil {
		held = r.exchangeHeldLocked(offer.RunID, false)
	}
	paired := len(offer.Seats) >= 2 && selfPaired(offer)
	if !paired && len(held) == 0 {
		return nil
	}
	relays := r.circuitRelays() && r.relaysAccepted != nil && r.relaysAccepted()
	return &offerLinks{r: r, reverse: r.reverseDial(), relays: relays, strict: paired && pairsAll(offer), held: held, classes: map[string]string{}}
}

func (r *RunConnector) exchangeLinksLocked(offer *runcontrol.SeatOffer) *offerLinks {
	if offer.Serve != nil {
		return nil
	}
	held := r.exchangeHeldLocked(offer.RunID, true)
	if len(offer.Seats) < 2 && len(held) == 0 {
		return nil
	}
	return &offerLinks{r: r, reverse: r.reverseDial(), strict: true, exchange: true, held: held, classes: map[string]string{}}
}

func (r *RunConnector) exchangeHeldLocked(runID string, lanes bool) []string {
	held := []string{}
	for _, seat := range r.seats {
		if seat.runID == runID && seat.serve == nil && !seat.left && (lanes || seat.offerStreams == nil) && !slices.Contains(held, seat.workerID) {
			held = append(held, seat.workerID)
		}
	}
	slices.Sort(held)
	return held
}

func pairsAll(offer *runcontrol.SeatOffer) bool {
	for _, lane := range offer.Streams.Lanes {
		if lane.From == offer.Role && lane.To == offer.Role && lane.Pair.All && lane.Pair.Within == "" && lane.Pair.FromShard == "" {
			return true
		}
	}
	return false
}

func (l *offerLinks) class(workerID string) string {
	if class, ok := l.classes[workerID]; ok {
		return class
	}
	observation, observed := l.r.registry.Observation(workerID)
	class := l.r.seatReachability(observation, observed, seatCircuitOf(observation))
	l.classes[workerID] = class
	return class
}

func (l *offerLinks) exclusions(used []string) (unlinked, homes []string) {
	linksAll := func(workerID, class string, others []string, relays bool) bool {
		for _, other := range others {
			if other != workerID && !circuitLinkedVia(class, l.class(other), l.reverse, relays) {
				return false
			}
		}
		return true
	}
	for _, observation := range l.r.registry.Observations() {
		workerID, class := observation.WorkerID, l.class(observation.WorkerID)
		switch {
		case !linksAll(workerID, class, l.held, false) || (l.strict && !linksAll(workerID, class, used, l.relays)):
			unlinked = append(unlinked, workerID)
		case class != actionrun.ReachabilityDirect:
			homes = append(homes, workerID)
		}
	}
	return unlinked, homes
}

func (l *offerLinks) unreachable(seatID string, placed, total int) error {
	rule := "links with the offer's other Workers"
	switch {
	case l.exchange:
		rule = "links without a relay with the run's other Workers here"
	case l.strict && len(l.held) > 0:
		rule = "links with the offer's other Workers, and without a relay with the Workers of the run's seats without lanes here,"
	case len(l.held) > 0:
		rule = "links without a relay with the Workers of the run's seats without lanes here"
	}
	return fmt.Errorf("%s: no Worker that %s takes seat %s (%d of %d placed)", pairUnreachable, rule, seatID, placed, total)
}

func selfPaired(offer *runcontrol.SeatOffer) bool {
	for _, lane := range offer.Streams.Lanes {
		if lane.From == offer.Role && lane.To == offer.Role {
			return true
		}
	}
	for _, collective := range offer.Streams.Collectives {
		if group, ok := offer.Streams.Groups[collective.Group]; ok && group.Role == offer.Role {
			return true
		}
	}
	return false
}

func (r *RunConnector) AttachReachability(prober *reachability.Prober) {
	r.reachability = prober
}

func (r *RunConnector) workerReachability(observation orchestrator.WorkerObservation) string {
	if r == nil || r.reachability == nil {
		return ""
	}
	return r.reachability.Class(observation)
}

func (r *RunConnector) seatReachability(observation orchestrator.WorkerObservation, observed bool, circuit *runcontrol.SeatCircuit) string {
	if !observed {
		return actionrun.ReachabilityRelayOnly
	}
	class := r.workerReachability(observation)
	if class == actionrun.ReachabilityDirect && circuit == nil {
		return actionrun.ReachabilityRelayOnly
	}
	return class
}

func seatCircuitOf(observation orchestrator.WorkerObservation) *runcontrol.SeatCircuit {
	switch {
	case len(observation.CircuitEndpoint) > 255 || !circuitEndpoint.MatchString(observation.CircuitEndpoint):
		return nil
	case len(observation.NodePublicKey) != ed25519.PublicKeySize || runcontrol.CircuitNodeID(observation.NodePublicKey) != observation.NodeID:
		return nil
	}
	return &runcontrol.SeatCircuit{NodeID: observation.NodeID, NodePublicKey: runcontrol.PublicKeyBase64(observation.NodePublicKey),
		Endpoint: observation.CircuitEndpoint}
}

func seatIdentityOf(observation orchestrator.WorkerObservation) *runcontrol.SeatCircuit {
	if len(observation.NodePublicKey) != ed25519.PublicKeySize || runcontrol.CircuitNodeID(observation.NodePublicKey) != observation.NodeID {
		return nil
	}
	return &runcontrol.SeatCircuit{NodeID: observation.NodeID, NodePublicKey: runcontrol.PublicKeyBase64(observation.NodePublicKey)}
}
