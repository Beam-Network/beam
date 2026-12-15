package contracts

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"time"
)

const (
	MaxRoomPeerObservationsPerTarget = 4
	MaxRoomPeerObservations          = 64

	maxRoomPeerConnectMicros   = 60_000_000
	maxRoomPeerObservationText = 64
)

type RoomPeerObservation struct {
	ObservationID  string `json:"observation_id"`
	TransferID     string `json:"transfer_id"`
	LaneID         string `json:"lane_id"`
	LeaseID        string `json:"lease_id"`
	TargetMemberID string `json:"target_member_id"`
	PeerAddress    string `json:"peer_address"`
	TCPConnectUS   int64  `json:"tcp_connect_us"`
	FirstChunk     int64  `json:"first_chunk"`
	ObservedAt     string `json:"observed_at"`
	AgentPublicKey string `json:"agent_public_key"`
	AgentSignature string `json:"agent_signature"`
}

func (observation RoomPeerObservation) Validate(transferID, laneID string, chunkStart, chunkEnd int64, lease TunnelLease) error {
	address, addressErr := netip.ParseAddr(observation.PeerAddress)
	signature, signatureErr := base64.RawURLEncoding.DecodeString(observation.AgentSignature)
	_, timeErr := time.Parse(time.RFC3339Nano, observation.ObservedAt)
	if observation.ObservationID == "" || len(observation.ObservationID) > maxRoomPeerObservationText ||
		transferID == "" || observation.TransferID != transferID || laneID == "" || observation.LaneID != laneID ||
		lease.LeaseID == "" || observation.LeaseID != lease.LeaseID ||
		lease.TargetMemberID == "" || observation.TargetMemberID != lease.TargetMemberID ||
		lease.AgentPublicKey == "" || observation.AgentPublicKey != lease.AgentPublicKey {
		return errors.New("room peer observation is not bound to this lane lease")
	}
	if addressErr != nil || address.Zone() != "" || address.String() != observation.PeerAddress {
		return errors.New("room peer observation address is not an IP literal")
	}
	if observation.TCPConnectUS < 0 || observation.TCPConnectUS > maxRoomPeerConnectMicros ||
		observation.FirstChunk < chunkStart || observation.FirstChunk > chunkEnd ||
		timeErr != nil || len(observation.ObservedAt) > maxRoomPeerObservationText ||
		signatureErr != nil || len(signature) != ed25519.SignatureSize {
		return errors.New("room peer observation is malformed")
	}
	return nil
}

func AddRoomPeerObservation(kept []RoomPeerObservation, observation RoomPeerObservation) ([]RoomPeerObservation, bool) {
	if len(kept) >= MaxRoomPeerObservationsPerTarget || slices.ContainsFunc(kept, func(other RoomPeerObservation) bool {
		return other.TargetMemberID == observation.TargetMemberID && other.PeerAddress == observation.PeerAddress
	}) {
		return kept, false
	}
	return append(slices.Clip(kept), observation), true
}

func SelectRoomPeerObservations(observations []RoomPeerObservation) []RoomPeerObservation {
	byMember := make(map[string][]RoomPeerObservation)
	for _, observation := range observations {
		byMember[observation.TargetMemberID], _ = AddRoomPeerObservation(byMember[observation.TargetMemberID], observation)
	}
	members := slices.Sorted(maps.Keys(byMember))
	taken := make(map[string]int, len(members))
	total := 0
	for rank := 0; rank < MaxRoomPeerObservationsPerTarget; rank++ {
		for _, member := range members {
			if total < MaxRoomPeerObservations && rank < len(byMember[member]) {
				taken[member]++
				total++
			}
		}
	}
	var selected []RoomPeerObservation
	for _, member := range members {
		selected = append(selected, byMember[member][:taken[member]]...)
	}
	return selected
}
