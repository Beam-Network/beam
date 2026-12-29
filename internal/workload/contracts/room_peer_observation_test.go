package contracts

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestRoomPeerObservationWireFields(t *testing.T) {
	encoded, err := json.Marshal(RoomPeerObservation{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{"agent_public_key", "agent_signature", "first_chunk", "lane_id", "lease_id", "observation_id",
		"observed_at", "peer_address", "target_member_id", "tcp_connect_us", "transfer_id"}
	got := make([]string, 0, len(fields))
	for name := range fields {
		got = append(got, name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("fields=%v, want %v", got, want)
	}
}

func TestRoomPeerObservationValidateBindsLaneLeaseAndShape(t *testing.T) {
	publicKey, _, _ := ed25519.GenerateKey(rand.Reader)
	otherKey, _, _ := ed25519.GenerateKey(rand.Reader)
	key := base64.RawURLEncoding.EncodeToString(publicKey)
	lease := TunnelLease{LeaseID: "lease-a", TargetMemberID: "member-a", AgentPublicKey: key}
	valid := func() RoomPeerObservation {
		return RoomPeerObservation{ObservationID: "6f1c2c8e-0f4a-4c8e-9d3b-1a2b3c4d5e6f", TransferID: "transfer-1",
			LaneID: "lane-1", LeaseID: "lease-a", TargetMemberID: "member-a", PeerAddress: "203.0.113.7",
			TCPConnectUS: 12345, FirstChunk: 2, ObservedAt: "2026-12-14T10:00:00.120000000Z", AgentPublicKey: key,
			AgentSignature: base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))}
	}
	check := func(observation RoomPeerObservation) error {
		return observation.Validate("transfer-1", "lane-1", 1, 3, lease)
	}
	if err := check(valid()); err != nil {
		t.Fatalf("valid observation rejected: %v", err)
	}
	for _, address := range []string{"2001:db8::7", "::ffff:203.0.113.7"} {
		observation := valid()
		observation.PeerAddress = address
		if err := check(observation); err != nil {
			t.Fatalf("address %q rejected: %v", address, err)
		}
	}
	for name, mutate := range map[string]func(*RoomPeerObservation){
		"no id":             func(o *RoomPeerObservation) { o.ObservationID = "" },
		"long id":           func(o *RoomPeerObservation) { o.ObservationID = strings.Repeat("a", 65) },
		"transfer":          func(o *RoomPeerObservation) { o.TransferID = "transfer-2" },
		"lane":              func(o *RoomPeerObservation) { o.LaneID = "lane-2" },
		"lease":             func(o *RoomPeerObservation) { o.LeaseID = "lease-b" },
		"member":            func(o *RoomPeerObservation) { o.TargetMemberID = "member-b" },
		"another key":       func(o *RoomPeerObservation) { o.AgentPublicKey = base64.RawURLEncoding.EncodeToString(otherKey) },
		"address with port": func(o *RoomPeerObservation) { o.PeerAddress = "203.0.113.7:443" },
		"bracketed address": func(o *RoomPeerObservation) { o.PeerAddress = "[2001:db8::7]" },
		"zoned address":     func(o *RoomPeerObservation) { o.PeerAddress = "fe80::1%eth0" },
		"non-RFC 5952 text": func(o *RoomPeerObservation) { o.PeerAddress = "2001:DB8:0:0:0:0:0:7" },
		"hostname":          func(o *RoomPeerObservation) { o.PeerAddress = "worker.example" },
		"negative connect":  func(o *RoomPeerObservation) { o.TCPConnectUS = -1 },
		"connect over 60 s": func(o *RoomPeerObservation) { o.TCPConnectUS = 60_000_001 },
		"chunk before lane": func(o *RoomPeerObservation) { o.FirstChunk = 0 },
		"chunk after lane":  func(o *RoomPeerObservation) { o.FirstChunk = 4 },
		"time":              func(o *RoomPeerObservation) { o.ObservedAt = "yesterday" },
		"short signature": func(o *RoomPeerObservation) {
			o.AgentSignature = base64.RawURLEncoding.EncodeToString(make([]byte, 63))
		},
		"padded signature": func(o *RoomPeerObservation) { o.AgentSignature = base64.URLEncoding.EncodeToString(make([]byte, 64)) },
		"no key":           func(o *RoomPeerObservation) { o.AgentPublicKey = "" },
	} {
		t.Run(name, func(t *testing.T) {
			observation := valid()
			mutate(&observation)
			if check(observation) == nil {
				t.Fatal("observation accepted")
			}
		})
	}
	if valid().Validate("transfer-1", "lane-1", 1, 3, TunnelLease{LeaseID: "lease-a", TargetMemberID: "member-a"}) == nil {
		t.Fatal("observation accepted for a lease without an agent key")
	}
}

func TestSelectRoomPeerObservationsDeduplicatesAndBounds(t *testing.T) {
	observation := func(member string, address int, chunk int64) RoomPeerObservation {
		return RoomPeerObservation{ObservationID: fmt.Sprintf("%s-%d-%d", member, address, chunk), TargetMemberID: member,
			PeerAddress: fmt.Sprintf("203.0.113.%d", address), FirstChunk: chunk}
	}
	if selected := SelectRoomPeerObservations(nil); selected != nil {
		t.Fatalf("no observations selected %+v", selected)
	}

	var sent []RoomPeerObservation
	for chunk, address := range []int{1, 2, 1, 3, 4, 5, 6} {
		sent = append(sent, observation("member-a", address, int64(chunk)))
	}
	selected := SelectRoomPeerObservations(sent)
	var ids []string
	for _, kept := range selected {
		ids = append(ids, kept.ObservationID)
	}
	if want := []string{"member-a-1-0", "member-a-2-1", "member-a-3-3", "member-a-4-4"}; !slices.Equal(ids, want) {
		t.Fatalf("kept %v, want %v", ids, want)
	}

	if selected := SelectRoomPeerObservations([]RoomPeerObservation{observation("member-a", 1, 0), observation("member-b", 1, 0)}); len(selected) != 2 {
		t.Fatalf("kept %+v", selected)
	}

	sent = nil
	for member := 0; member < 20; member++ {
		for address := 1; address <= 4; address++ {
			sent = append(sent, observation(fmt.Sprintf("member-%02d", member), address, int64(address)))
		}
	}
	selected = SelectRoomPeerObservations(sent)
	perMember := map[string]int{}
	for index, kept := range selected {
		perMember[kept.TargetMemberID]++
		if index > 0 && selected[index-1].TargetMemberID > kept.TargetMemberID {
			t.Fatal("selection is not ordered by member")
		}
	}
	if len(selected) != MaxRoomPeerObservations || len(perMember) != 20 {
		t.Fatalf("selected %d observations of %d members", len(selected), len(perMember))
	}
	for member, count := range perMember {
		if count < 3 || count > MaxRoomPeerObservationsPerTarget {
			t.Fatalf("%s kept %d observations", member, count)
		}
	}

	kept := make([]RoomPeerObservation, 1, 4)
	kept[0] = observation("member-a", 1, 0)
	grown, ok := AddRoomPeerObservation(kept, observation("member-a", 2, 1))
	if !ok || len(grown) != 2 || &grown[0] == &kept[0] {
		t.Fatal("observation was appended into the caller's array")
	}
}
