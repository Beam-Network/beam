package contracts

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRoomWorkloadOfferWireIsCanonicalFlatEnvelope(t *testing.T) {
	value := RoomWorkloadOfferWire[MessageUnitDetails]{Type: RoomWorkloadOffer, SchemaVersion: RoomWorkloadSchema,
		Kind: domain.KindRoomMessage, WorkloadID: "work-1", RoomID: "room-1", ChannelID: "channel-1",
		SourceMemberID: "alice", DestinationSnapshot: RoomDestinationSnapshot{SnapshotVersion: 2,
			Targets: []RoomWireTarget{{MemberID: "bob"}}}, AuthorizationEpoch: 3, PlanEpoch: 4,
		UnitID: "unit-1", Epoch: 5, Attempt: 1, RequiredCapacity: RoomCapacityRequirement{Capability: "room.message", Units: 1},
		PathAuthorizations: RoomPathAuthorizations{
			Source: RoomPathAuthorization{PathID: "unit-1/epoch-5/attempt-1/source", Role: "source", Protocol: "btr-message",
				ExpiresAt: time.Now().Add(time.Hour).UTC(), CoordinatorSignature: "source-signature"},
			Targets: []RoomPathAuthorization{{PathID: "unit-1/epoch-5/attempt-1/target/bob", Role: "target", TargetMemberID: "bob",
				Protocol: "btr-message", ExpiresAt: time.Now().Add(time.Hour).UTC(), CoordinatorSignature: "target-signature"}},
		},
		OfferExpiresAt: time.Now().Add(time.Hour).UTC(), Details: MessageUnitDetails{MessageID: "message-1",
			ContentType: "application/json", SizeBytes: 42}}
	if err := value.Validate(time.Now(), false); err != nil {
		t.Fatal(err)
	}
	stale := value
	stale.Attempt++
	if err := stale.Validate(time.Now(), false); err == nil {
		t.Fatal("a path authorization from an older attempt was accepted")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, required := range []string{`"schema_version":"room-workload/v1"`, `"destination_snapshot"`, `"path_authorizations"`,
		`"message_id":"message-1"`, `"content_type":"application/json"`, `"size_bytes":42`} {
		if !strings.Contains(text, required) {
			t.Fatalf("canonical field %s missing from %s", required, text)
		}
	}
	for _, forbidden := range []string{`"identity"`, `"definition"`, `"worker_spec"`} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("private field %s leaked into canonical wire: %s", forbidden, text)
		}
	}
}

func TestCanonicalUnitDetailsKeepEveryStrategyField(t *testing.T) {
	cases := []struct {
		name  string
		value any
		keys  []string
	}{
		{"message", MessageUnitDetails{MessageID: "m", ContentType: "application/json", SizeBytes: 1},
			[]string{"message_id", "content_type", "size_bytes"}},
		{"command", CommandUnitDetails{CommandID: "c", Command: "ping", Request: map[string]any{}, TimeoutMS: 1},
			[]string{"command_id", "command", "request", "timeout_ms"}},
		{"stream", StreamUnitDetails{SessionID: "s", Protocol: RoomStreamProtectionProtocol, BackpressurePolicy: "block",
			MaxBufferBytes: RoomStreamMinBufferBytes, HeartbeatTimeoutMS: 30_000},
			[]string{"session_id", "resume_from_sequence", "replay", "protocol", "backpressure_policy", "max_buffer_bytes",
				"heartbeat_timeout_ms"}},
		{"media", MediaUnitDetails{SessionID: "s", Service: "relay", Tracks: []MediaTrack{{TrackID: "t", Kind: "audio"}}, Layers: []MediaLayer{}},
			[]string{"session_id", "resume_from_sequence", "replay", "service", "tracks", "layers", "protection"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := json.Marshal(test.value)
			if err != nil {
				t.Fatal(err)
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &object); err != nil {
				t.Fatal(err)
			}
			if len(object) != len(test.keys) {
				t.Fatalf("fields=%v want=%v payload=%s", object, test.keys, encoded)
			}
			for _, key := range test.keys {
				if _, ok := object[key]; !ok {
					t.Fatalf("field %q missing from %s", key, encoded)
				}
			}
		})
	}
}

func TestCommandOutcomeKeepsEmptyRespondedPayload(t *testing.T) {
	encoded, err := json.Marshal(CommandOutcome{TargetMemberID: "bob", State: "responded", Response: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"response":{}`) {
		t.Fatalf("canonical responded outcome lost its empty response: %s", encoded)
	}
}

func TestRoomWorkloadZeroTargetsRequireLateJoin(t *testing.T) {
	now := time.Now()
	offer := RoomWorkloadOfferWire[MediaUnitDetails]{Type: RoomWorkloadOffer, SchemaVersion: RoomWorkloadSchema,
		Kind: domain.KindRoomMedia, WorkloadID: "work-1", RoomID: "room-1", ChannelID: "channel-1", SourceMemberID: "alice",
		AuthorizationEpoch: 3, PlanEpoch: 4, UnitID: "unit-1", Epoch: 5, Attempt: 1,
		DestinationSnapshot: RoomDestinationSnapshot{SnapshotVersion: 4, Targets: []RoomWireTarget{}},
		RequiredCapacity:    RoomCapacityRequirement{Capability: RoomMediaWebRTCCapability, Units: 1},
		PathAuthorizations: RoomPathAuthorizations{Targets: []RoomPathAuthorization{},
			Source: RoomPathAuthorization{PathID: "unit-1/epoch-5/attempt-1/source", Role: "source", Protocol: "webrtc",
				ExpiresAt: now.Add(time.Hour).UTC(), CoordinatorSignature: "source-signature"}},
		OfferExpiresAt: now.Add(time.Hour).UTC(), Details: MediaUnitDetails{SessionID: "session-1", Service: "publish",
			Profile: RoomMediaWebRTCWorkerProfile, Tracks: []MediaTrack{{TrackID: "video-main", Kind: "video"}}, Layers: []MediaLayer{}}}
	if err := offer.Validate(now, false); err == nil {
		t.Fatal("zero-target offer was accepted without late join")
	}
	if err := offer.Validate(now, true); err != nil {
		t.Fatalf("late-join offer was rejected: %v", err)
	}
	submit := RoomWorkloadSubmitWire[MediaDefinitionDetails]{Type: RoomWorkloadSubmit, SchemaVersion: RoomWorkloadSchema,
		Kind: domain.KindRoomMedia, WorkloadID: "work-1", IdempotencyKey: "key-1", RoomID: "room-1", ChannelID: "channel-1",
		SourceMemberID: "alice", Targets: []RoomWireTarget{}, AuthorizationEpoch: 3, PlanEpoch: 4,
		RequiredCapacity: RoomCapacityRequirement{Capability: RoomMediaWebRTCCapability, Units: 1}, ExpiresAt: now.Add(time.Hour).UTC()}
	if err := submit.Validate(now, false); err == nil {
		t.Fatal("zero-target submission was accepted without late join")
	}
	if err := submit.Validate(now, true); err != nil {
		t.Fatalf("late-join submission was rejected: %v", err)
	}
}
