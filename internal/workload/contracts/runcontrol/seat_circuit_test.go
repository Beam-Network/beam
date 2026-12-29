package runcontrol

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"reflect"
	"testing"
)

func TestSeatProvisionedCircuit(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	subject := BuildSubject("testnet", "orch", "5hotkey", "seat_provisioned")
	message := func(identity *SeatCircuit) SeatProvisioned {
		return SeatProvisioned{Header: Header{Type: "seat_provisioned", SchemaVersion: RunOrchSchemaVersion, MessageID: "om_1"},
			RunID: "drun_1", OfferID: "off_1", ProvisionedAt: "2026-11-13T12:00:00Z", Seats: []ProvisionedSeat{
				{SeatID: "seat_1", AttemptID: "att_1", WorkerID: "worker-0"},
				{SeatID: "seat_2", AttemptID: "att_2", WorkerID: "worker-1", Circuit: identity},
			}}
	}
	valid := message(&SeatCircuit{NodeID: CircuitNodeID(public), NodePublicKey: PublicKeyBase64(public), Endpoint: "203.0.113.7:7443"})
	data, err := Encode(valid)
	if err != nil {
		t.Fatalf("a seat with its circuit identity: %v", err)
	}
	decoded, err := Decode(subject, data, DecodeOptions{Direction: "orch"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*decoded.(*SeatProvisioned), valid) {
		t.Fatalf("round trip: %+v", decoded)
	}

	for name, case_ := range map[string]struct {
		identity *SeatCircuit
		path     string
	}{
		"another key's node id": {&SeatCircuit{NodeID: CircuitNodeID(other), NodePublicKey: PublicKeyBase64(public), Endpoint: "203.0.113.7:7443"},
			"seats.1.circuit.node_id"},

		"no endpoint, no class": {&SeatCircuit{NodeID: CircuitNodeID(public), NodePublicKey: PublicKeyBase64(public)}, "seats.1.reachability"},
		"a malformed node id": {&SeatCircuit{NodeID: "node_x", NodePublicKey: PublicKeyBase64(public), Endpoint: "203.0.113.7:7443"},
			"seats.1.circuit.node_id"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Encode(message(case_.identity))
			var refusal *ValidationError
			if !errors.As(err, &refusal) {
				t.Fatalf("expected a refusal, got %v", err)
			}
			for _, issue := range refusal.Issues {
				if issue.Code != InvalidValue || issue.Path != case_.path {
					t.Fatalf("expected invalid_value at %s, got %v", case_.path, refusal)
				}
			}
		})
	}
}

func TestSeatProvisionedLaneKey(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	message := func(laneKey string) *SeatProvisioned {
		return &SeatProvisioned{Header: Header{Type: "seat_provisioned", SchemaVersion: RunOrchSchemaVersion, MessageID: "om_1"},
			RunID: "drun_1", OfferID: "off_1", ProvisionedAt: "2026-11-13T12:00:00Z",
			Seats: []ProvisionedSeat{{SeatID: "seat_1", AttemptID: "att_1", WorkerID: "worker-0", LaneKey: laneKey}}}
	}
	lanes := &SeatOffer{RunID: "drun_1", OfferID: "off_1", Streams: &SeatOfferStreams{}}
	plain := &SeatOffer{RunID: "drun_1", OfferID: "off_1"}
	if _, err := Encode(*message(PublicKeyBase64(public))); err != nil {
		t.Fatalf("a seat with its lane key: %v", err)
	}
	if err := CheckSeatProvisioned(lanes, message(PublicKeyBase64(public))); err != nil {
		t.Fatalf("a lane seat with its lane key: %v", err)
	}
	if err := CheckSeatProvisioned(plain, message("")); err != nil {
		t.Fatalf("a seat without streams and without a lane key: %v", err)
	}
	if _, err := Encode(*message("not-a-key")); err == nil {
		t.Fatal("a lane key that is not a 32-byte key encodes")
	}
	for name, check := range map[string]struct {
		offer   *SeatOffer
		laneKey string
	}{"a lane seat without its lane key": {lanes, ""}, "a lane key without streams": {plain, PublicKeyBase64(public)}} {
		var refusal *ValidationError
		if err := CheckSeatProvisioned(check.offer, message(check.laneKey)); !errors.As(err, &refusal) || len(refusal.Issues) != 1 ||
			refusal.Issues[0].Code != InvalidValue || refusal.Issues[0].Path != "seats.0.lane_key" {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
