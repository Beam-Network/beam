package roomworkloads

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/roomworkload"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestStrategiesPreserveExpectedKindsAndClasses(t *testing.T) {
	cases := []struct {
		kind  domain.Kind
		class domain.Class
	}{
		{newDatagramStrategy().kind, newDatagramStrategy().class},
		{newMessageStrategy().kind, newMessageStrategy().class},
		{newCommandStrategy().kind, newCommandStrategy().class},
		{newStreamStrategy().kind, newStreamStrategy().class},
		{newMediaStrategy().kind, newMediaStrategy().class},
	}
	want := []struct {
		kind  domain.Kind
		class domain.Class
	}{
		{domain.KindRoomDatagram, domain.ClassSession}, {domain.KindRoomMessage, domain.ClassJob},
		{domain.KindRoomCommand, domain.ClassJob}, {domain.KindRoomStream, domain.ClassSession},
		{domain.KindRoomMedia, domain.ClassService},
	}
	for index := range want {
		if cases[index] != want[index] {
			t.Fatalf("strategy %d=%+v want %+v", index, cases[index], want[index])
		}
	}
}

func TestCanonicalStreamOfferRequiresZeroValuedFields(t *testing.T) {
	encoded := []byte(`{"details":{"session_id":"s","protocol":"tcp","backpressure_policy":"block","max_buffer_bytes":1024}}`)
	if err := requireCanonicalDetails(encoded, "room_workload_offer", domain.KindRoomStream); err == nil {
		t.Fatal("missing resume_from_sequence and replay must be rejected at the BeamCore border")
	}
	fields := `"session_id":"s","resume_from_sequence":0,"replay":false,"protocol":"beam-mls-stream-v1",` +
		`"backpressure_policy":"block","max_buffer_bytes":131072`
	if err := requireCanonicalDetails([]byte(`{"details":{`+fields+`}}`), "room_workload_offer", domain.KindRoomStream); err == nil {
		t.Fatal("a stream offer without heartbeat_timeout_ms must be rejected at the BeamCore border")
	}
	complete := []byte(`{"details":{` + fields + `,"heartbeat_timeout_ms":30000}}`)
	if err := requireCanonicalDetails(complete, "room_workload_offer", domain.KindRoomStream); err != nil {
		t.Fatalf("complete stream offer rejected: %v", err)
	}
}

func TestOfferDefinitionIDScopesIdempotencyToExecutionAttempt(t *testing.T) {
	identity := contracts.RoomWorkloadIdentity{WorkloadID: "workload-1", UnitID: "unit-1", Epoch: 7, Attempt: 2}
	got := offerDefinitionID(identity)
	if got == "" || got != offerDefinitionID(identity) {
		t.Fatalf("offer definition id is not stable: %q", got)
	}

	changed := []contracts.RoomWorkloadIdentity{identity, identity, identity, identity}
	changed[0].WorkloadID = "workload-2"
	changed[1].UnitID = "unit-2"
	changed[2].Epoch++
	changed[3].Attempt++
	for _, candidate := range changed {
		if candidateID := offerDefinitionID(candidate); candidateID == got {
			t.Fatalf("offer identity %+v reused definition id %q", candidate, got)
		}
	}
}

func TestNewestAttemptWinsLogicalWorkloadLookup(t *testing.T) {
	now := time.Now().UTC()
	base := record[contracts.MessageUnitDetails, contracts.MessageProgressDetails]{
		Definition: roomworkload.RoomWorkloadDefinition[contracts.RoomWorkloadDefinition[contracts.MessageUnitDetails]]{
			Workload: contracts.RoomWorkloadDefinition[contracts.MessageUnitDetails]{
				Identity: contracts.RoomWorkloadIdentity{Epoch: 4, Attempt: 1},
			},
		},
		UpdatedAt: now,
	}
	newerAttempt := base
	newerAttempt.Definition.Workload.Identity.Attempt = 2
	if !recordIsNewer(newerAttempt, base) || recordIsNewer(base, newerAttempt) {
		t.Fatal("higher attempt was not selected as newer")
	}
	newerEpoch := base
	newerEpoch.Definition.Workload.Identity.Epoch = 5
	if !recordIsNewer(newerEpoch, newerAttempt) {
		t.Fatal("higher epoch must supersede attempt ordering")
	}
	updated := base
	updated.UpdatedAt = now.Add(time.Second)
	if !recordIsNewer(updated, base) {
		t.Fatal("updated record was not selected for an equal attempt")
	}
}

func TestMediaRuntimeRequiresCleanHTTPSCertificatePinAndRoleTokens(t *testing.T) {
	publisherToken := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	viewerToken := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	runtime := func() contracts.MediaRuntime {
		return contracts.MediaRuntime{SchemaVersion: contracts.RoomMediaRuntimeSchema,
			Capability: contracts.RoomMediaWebRTCCapability, Transport: "worker_sfu",
			BaseURL:              "https://worker.example.test:9460/v1/rooms/session",
			PublisherAccessToken: publisherToken, ViewerAccessToken: viewerToken,
			TLSCertificateSHA256: strings.Repeat("ab", 32), ExpiresAt: time.Now().Add(time.Hour).UTC()}
	}
	valid := runtime()
	if err := validateMediaRuntime(&valid); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*contracts.MediaRuntime){
		"plain http": func(value *contracts.MediaRuntime) {
			value.BaseURL = "http://worker.example.test:9460/v1/rooms/session"
		},
		"user info": func(value *contracts.MediaRuntime) {
			value.BaseURL = "https://user@worker.example.test/v1/rooms/session"
		},
		"query":         func(value *contracts.MediaRuntime) { value.BaseURL += "?token=value" },
		"fragment":      func(value *contracts.MediaRuntime) { value.BaseURL += "#fragment" },
		"missing pin":   func(value *contracts.MediaRuntime) { value.TLSCertificateSHA256 = "" },
		"short pin":     func(value *contracts.MediaRuntime) { value.TLSCertificateSHA256 = strings.Repeat("ab", 31) },
		"uppercase pin": func(value *contracts.MediaRuntime) { value.TLSCertificateSHA256 = strings.Repeat("AB", 32) },
		"non-hex pin":   func(value *contracts.MediaRuntime) { value.TLSCertificateSHA256 = strings.Repeat("zz", 32) },
		"v1 schema":     func(value *contracts.MediaRuntime) { value.SchemaVersion = "" },
		"shared token":  func(value *contracts.MediaRuntime) { value.ViewerAccessToken = value.PublisherAccessToken },
		"missing viewer token": func(value *contracts.MediaRuntime) {
			value.ViewerAccessToken = ""
		},
		"short publisher token": func(value *contracts.MediaRuntime) {
			value.PublisherAccessToken = "token"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			value := runtime()
			mutate(&value)
			if err := validateMediaRuntime(&value); err == nil {
				t.Fatal("Orchestrator accepted a media runtime BeamCore rejects")
			}
		})
	}
}

func TestMediaStrategyMatchesWorkerAdmission(t *testing.T) {
	now := time.Now().UTC()
	definition := func() genericDefinition[contracts.MediaUnitDetails] {
		return genericDefinition[contracts.MediaUnitDetails]{Workload: contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{
			Schema: contracts.RoomWorkloadSchema,
			Identity: contracts.RoomWorkloadIdentity{WorkloadID: "workload-1", Kind: domain.KindRoomMedia, RoomID: "room-1",
				ChannelID: "channel-1", SourceMemberID: "alice", TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 1,
				UnitID: "unit-1", Epoch: 1, Attempt: 1, ExpiresAt: now.Add(time.Hour)},
			Source: contracts.RoomPathIntent{PathID: "unit-1/source", Role: "source"},
			Targets: []contracts.RoomInternalTarget{{MemberID: "bob",
				Path: contracts.RoomPathIntent{PathID: "unit-1/target/bob", Role: "target", TargetMemberID: "bob"}}},
			RequiredCapacity: contracts.RoomCapacityRequirement{Capability: contracts.RoomMediaWebRTCCapability, Units: 1},
			Details: contracts.MediaUnitDetails{SessionID: "session-1", Service: "publish", Profile: contracts.RoomMediaWebRTCWorkerProfile,
				Tracks: []contracts.MediaTrack{{TrackID: "video-main", Kind: "video"}}, Layers: []contracts.MediaLayer{},
				Protection: contracts.MediaProtection{Scheme: contracts.RoomMediaProtectionSchemeV1,
					KeyScope: contracts.RoomMediaProtectionChannel, Required: true}},
		}}
	}
	strategy := newMediaStrategy()
	if err := strategy.ValidateDefinition(definition(), now); err != nil {
		t.Fatal(err)
	}
	type workload = contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]
	cases := map[string]func(*workload){
		"two capacity units":     func(value *workload) { value.RequiredCapacity.Units = 2 },
		"legacy capacity":        func(value *workload) { value.RequiredCapacity.Capability = "room.media" },
		"lifetime over 23 hours": func(value *workload) { value.Identity.ExpiresAt = now.Add(23*time.Hour + time.Minute) },
		"data track": func(value *workload) {
			value.Details.Tracks = append(value.Details.Tracks, contracts.MediaTrack{TrackID: "data-main", Kind: "data"})
		},
		"duplicate track id": func(value *workload) {
			value.Details.Tracks = append(value.Details.Tracks, contracts.MediaTrack{TrackID: "video-main", Kind: "audio"})
		},
		"source as target": func(value *workload) {
			value.Targets = append(value.Targets, contracts.RoomInternalTarget{MemberID: "alice",
				Path: contracts.RoomPathIntent{PathID: "unit-1/target/alice", Role: "target", TargetMemberID: "alice"}})
		},
		"replay": func(value *workload) { value.Details.Replay = true },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			value := definition()
			mutate(&value.Workload)
			if err := strategy.ValidateDefinition(value, now); err == nil {
				t.Fatal("Orchestrator admitted WebRTC media outside the worker contract")
			}
		})
	}
	legacy := definition()
	legacy.Workload.RequiredCapacity = contracts.RoomCapacityRequirement{Capability: "room.media", Units: 2}
	legacy.Workload.Details.Profile = contracts.RoomMediaLegacyProfile
	legacy.Workload.Details.Protection = contracts.MediaProtection{}
	legacy.Workload.Details.Tracks = append(legacy.Workload.Details.Tracks, contracts.MediaTrack{TrackID: "data-main", Kind: "data"})
	if err := strategy.ValidateDefinition(legacy, now); err != nil {
		t.Fatalf("legacy media admission changed: %v", err)
	}
}
