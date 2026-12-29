package runs

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"slices"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func lanesStart(start *runcontrol.SeatStart) bool {
	return start.Session != nil && slices.Contains(start.Session.Features, runcontrol.FeatureSeatSocket)
}

func (r *RunConnector) laneKey(runID, workerID string) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(runseat.LaneKeySeed(r.key.Seed(), runID, workerID))
}

func (r *RunConnector) lanePublicKey(runID, workerID string) string {
	return runseat.LanePublicKey(runseat.LaneKeySeed(r.key.Seed(), runID, workerID))
}

func (r *RunConnector) seatStreams(start *runcontrol.SeatStart, seat runSeat) (*runseat.Streams, string, string) {
	if seat.runtime != "oci" {
		return nil, "runtime_unsupported", "a seat socket needs an oci session program"
	}
	if seat.offerStreams == nil {
		return nil, "protocol_unsupported", "the seat's offer carried no streams (seat_offer.streams): its Worker cannot serve a seat socket"
	}
	if seat.offerStreams.EngineKey.KeyID != start.EngineKeyID {
		return nil, "invalid_payload", "the seat's engine key " + start.EngineKeyID + " is not its offer's"
	}
	return &runseat.Streams{SeatOfferStreams: *seat.offerStreams, LaneKey: hex.EncodeToString(r.laneKey(start.RunID, seat.workerID).Seed())}, "", ""
}

func (r *RunConnector) handleSeatStreams(ctx context.Context, message *runcontrol.SeatStreams) {
	r.mu.Lock()
	forwarded := r.laneStreamsLocked(message)
	r.mu.Unlock()
	r.forward(ctx, message.RunID, message.SeatID, forwarded)
}

func (r *RunConnector) laneStreamsLocked(message *runcontrol.SeatStreams) runseat.Message {
	peers := map[string]runseat.LanePeer{}
	keys := r.laneKeys[message.RunID]
	if keys == nil {
		keys = map[string]ed25519.PublicKey{}
		r.laneKeys[message.RunID] = keys
	}
	crossed := map[string]exchangeCrossPeer{}
	if cross := r.crossLocked(message.RunID); cross != nil {
		for _, peer := range cross.Peers {
			crossed[peer.SeatID] = peer
		}
	}
	named := []string{message.SeatID}
	for _, grant := range message.Grants {
		named = append(named, grant.FromSeat, grant.ToSeat)
	}
	for _, seatID := range named {
		if _, done := peers[seatID]; done {
			continue
		}
		if seat, ours := r.seats[runSeatKey(message.RunID, seatID)]; ours {
			if seat.start == nil {
				continue
			}
			key := r.laneKey(message.RunID, seat.workerID).Public().(ed25519.PublicKey)
			keys[seatID] = key
			peers[seatID] = runseat.LanePeer{NodeID: seat.nodeID, LaneKey: base64.StdEncoding.EncodeToString(key)}
			continue
		}

		peer, found := crossed[seatID]
		if !found {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(peer.LaneKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			continue
		}
		keys[seatID] = key
		peers[seatID] = runseat.LanePeer{NodeID: peer.NodeID, LaneKey: peer.LaneKey}
	}

	for _, peer := range message.LanePeers {
		key, err := base64.StdEncoding.DecodeString(peer.PublicKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			continue
		}
		keys[peer.SeatID] = key
	}
	circuitID := ""
	if r.streamCircuitLocked(message.RunID) {
		circuitID = runExchangeCircuitID(message.RunID)
	}
	if seat, live := r.liveSeat(message.RunID, message.SeatID); live {
		seat.streams = message
	}
	return runseat.Message{Type: runseat.MessageSeatStreams, SeatStreams: message, LanePeers: peers, Circuit: circuitID}
}

func (r *RunConnector) streamCircuitLocked(runID string) bool {
	for _, session := range r.sessions {
		if session.offer.Details.RunID == runID && !session.closing && slices.Contains(session.offer.Details.Protocols, runseat.StreamProtocol) {
			return true
		}
	}
	return false
}

func (r *RunConnector) streamsAgain(ctx context.Context, runID string) {
	r.mu.Lock()
	var messages []*runcontrol.SeatStreams
	for _, seat := range r.seats {
		if seat.runID == runID && seat.streams != nil && seat.start != nil && seat.stopReason == "" {
			messages = append(messages, seat.streams)
		}
	}
	r.mu.Unlock()
	for _, message := range messages {
		r.handleSeatStreams(ctx, message)
	}
}

func (r *RunConnector) forgetRunLocked(runID string) {
	for _, seat := range r.seats {
		if seat.runID == runID {
			return
		}
	}
	delete(r.laneKeys, runID)
}
