package runs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func runExchangeCircuitID(runID string) string {
	sum := sha256.Sum256([]byte(runID))
	return "xch_" + hex.EncodeToString(sum[:16])
}

func crossPlanVersion(planVersion uint64) uint64 { return planVersion << 32 }

const exchangeLockStripes = 64

func exchangeLockIndex(runID string) int {
	sum := sha256.Sum256([]byte(runID))
	return int(sum[0]) % exchangeLockStripes
}

func (e *runExchange) nextVersion(now time.Time) uint64 {
	return max(e.version&^math.MaxUint32|uint64(now.Unix()), e.version+1)
}

func olderCross(admitted, offered *exchangeCross) bool {
	return admitted != nil && offered != nil && offered.PlanVersion < admitted.PlanVersion
}

func laterOffer(a, b exchangeSessionOffer) bool {
	return a.Epoch > b.Epoch || (a.Epoch == b.Epoch && a.Attempt > b.Attempt)
}

func (r *RunConnector) crossLocked(runID string) *exchangeCross {
	var latest *exchangeSession
	for _, session := range r.sessions {
		if session.offer.Details.RunID == runID && !session.closing && (latest == nil || laterOffer(session.offer, latest.offer)) {
			latest = session
		}
	}
	if latest == nil {
		return nil
	}
	return latest.offer.Details.Cross
}

func (r *RunConnector) updateExchange(ctx context.Context, runID string) error {

	exchangeLock := &r.exchangeLocks[exchangeLockIndex(runID)]
	exchangeLock.Lock()
	defer exchangeLock.Unlock()
	now := time.Now()
	peers := []circuit.Peer{}
	r.mu.Lock()
	crossPlan := r.crossLocked(runID) != nil
	workerSeats := map[string][]*runSeat{}
	for _, session := range r.sessions {
		if session.offer.Details.RunID != runID {
			continue
		}
		for _, entry := range session.offer.Details.Seats {
			seat, ok := r.seats[runSeatKey(runID, entry.SeatID)]
			if !ok || seat.attemptID != entry.AttemptID {
				continue
			}
			workerSeats[seat.workerID] = append(workerSeats[seat.workerID], seat)
		}
	}
	workerIDs := slices.Sorted(maps.Keys(workerSeats))

	older := func(workerID string) bool {
		observation, ok := r.registry.Observation(workerID)
		return ok && observation.NodeID != "" && !slices.Contains(observation.Capabilities, runseat.CircuitCrossCapability)
	}
	planCross := r.crossLocked(runID)
	planVersion := uint64(0)
	if planCross != nil {
		planVersion = crossPlanVersion(planCross.PlanVersion)
	}
	var crossLinks bool
	switch current := r.exchange[runID]; {
	case !crossPlan || len(workerIDs) == 0:
	case current != nil && current.linksVersion != 0 && current.linksVersion == planVersion:
		crossLinks = current.crossLinks
	default:
		crossLinks = (current != nil && current.crossLinks) || !slices.ContainsFunc(workerIDs, older)
	}
	leftOutOlder := 0
	for _, workerID := range workerIDs {
		observation, ok := r.registry.Observation(workerID)
		if !ok || observation.NodeID == "" {
			continue
		}
		if crossLinks && older(workerID) {
			leftOutOlder++
			continue
		}

		keep := (crossPlan && !crossLinks) || (!crossPlan && r.readDirect[runID][workerID])
		peers = append(peers, circuit.Peer{WorkerID: workerID, NodeID: observation.NodeID, Endpoint: planEndpoint(observation, workerSeats[workerID], keep),
			Roles: []string{"seat"}, Capabilities: []string{runseat.ExchangeCapability}})
	}
	peers, leftOut := r.reverseDialPeersLocked(peers, crossPlan && !crossLinks)
	if leftOutOlder > 0 {
		log.Printf("run %s circuit: %d Workers without %s left out of its cross plan, which links home Workers across orchestrators",
			runID, leftOutOlder, runseat.CircuitCrossCapability)
	}
	cross := r.crossLocked(runID)
	var foreign []string
	if cross != nil {
		if len(peers) == 0 {
			r.mu.Unlock()
			return errors.New("no seat of the run's session here has a Worker serving circuits")
		}

		withEndpoint := map[string]string{}
		for _, peer := range cross.Peers {
			if peer.Endpoint != "" && withEndpoint[peer.WorkerID] == "" {
				withEndpoint[peer.WorkerID] = peer.Endpoint
			}
		}
		for _, peer := range cross.Peers {
			if slices.Contains(foreign, peer.WorkerID) {
				continue
			}
			peer.Endpoint = withEndpoint[peer.WorkerID]
			if peer.Endpoint == "" && !crossLinks {

				leftOut++
				continue
			}
			foreign = append(foreign, peer.WorkerID)
			peers = append(peers, circuit.Peer{WorkerID: peer.WorkerID, NodeID: peer.NodeID, Endpoint: peer.Endpoint,
				Roles: []string{"seat"}, Capabilities: []string{runseat.ExchangeCapability}})
		}
	}
	relays := []circuit.PlanRelay{}
	if !crossPlan || crossLinks {
		relays = r.planRelaysLocked(runID, peers, cross)
	}
	slices.SortFunc(peers, func(a, b circuit.Peer) int { return strings.Compare(a.WorkerID, b.WorkerID) })

	names := make([]string, 0, len(peers))
	for _, peer := range peers {
		names = append(names, peer.WorkerID+"|"+peer.Endpoint)
	}
	for _, relay := range relays {
		names = append(names, "relay|"+relay.RelayID+"|"+relay.URL+"|"+relay.CertSHA256+"|"+relay.Nodes[0]+"|"+relay.Nodes[1]+"|"+
			relay.Tokens[relay.Nodes[0]]+"|"+relay.Tokens[relay.Nodes[1]])
	}
	crossVersion := uint64(0)
	if cross != nil {
		crossVersion = crossPlanVersion(cross.PlanVersion)
	}
	exchange := r.exchange[runID]
	if (exchange == nil && len(peers) < 2) || (exchange != nil && exchange.cross == crossVersion && slices.Equal(exchange.peers, names)) {
		r.mu.Unlock()
		return nil
	}
	if leftOut > 0 {
		log.Printf("run %s circuit: %d Workers without a circuit endpoint left out: a Worker of the circuit does not link by reverse dial (%s, or %s in a cross plan)",
			runID, leftOut, runseat.CircuitReverseCapability, runseat.CircuitCrossCapability)
	}
	if exchange == nil {
		exchange = &runExchange{circuitID: runExchangeCircuitID(runID)}
		r.exchange[runID] = exchange
	}
	version := crossVersion
	switch {
	case len(peers) < 2:
		version, crossVersion, names = exchange.nextVersion(now), 0, nil
	case cross != nil:
		exchange.token = cross.Token
	default:
		version = exchange.nextVersion(now)
		if exchange.token == "" || exchange.cross != 0 {
			token, err := circuit.NewToken()
			if err != nil {
				r.mu.Unlock()
				return err
			}
			exchange.token = token
		}
	}
	exchange.peers, exchange.version, exchange.cross = names, version, crossVersion
	if cross != nil && len(peers) >= 2 {

		exchange.crossLinks, exchange.linksVersion = crossLinks, version
	}
	circuitID, token := exchange.circuitID, exchange.token
	if len(peers) < 2 && !r.holdsRunLocked(runID) {
		delete(r.exchange, runID)
		delete(r.readDirect, runID)
		delete(r.relayRoutes, runID)
	}
	r.mu.Unlock()

	r.persist()
	var err error
	switch {
	case len(peers) < 2:
		return r.circuits.RevokeCircuit(ctx, circuit.Revocation{CircuitID: circuitID, WorkloadID: circuitID,
			PlanVersion: version, Reason: "the run's exchange sessions hold fewer than two Workers here", RevokedAt: now})
	case cross != nil:
		plan := circuit.Plan{CircuitID: circuitID, WorkloadID: circuitID, PlanVersion: version,
			Token: token, Peers: peers, ExpiresAt: now.Add(runSeatAssignment), IssuedAt: now}
		if len(relays) > 0 {

			plan.Relays = relays
		}
		err = r.circuits.UpsertCrossCircuit(ctx, plan, foreign)
	default:
		plan := circuit.Plan{CircuitID: circuitID, WorkloadID: circuitID, PlanVersion: version,
			Token: token, Peers: peers, ExpiresAt: now.Add(runSeatAssignment), IssuedAt: now}
		if len(relays) > 0 {
			plan.Relays = relays
		}
		err = r.circuits.UpsertCircuit(ctx, plan)
	}
	if err != nil {

		r.mu.Lock()
		if exchange.version == version {
			exchange.peers = nil
		}
		r.mu.Unlock()
	}
	return err
}

func (r *RunConnector) holdsRunLocked(runID string) bool {
	for _, seat := range r.seats {
		if seat.runID == runID {
			return true
		}
	}
	return false
}
