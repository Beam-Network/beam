package contracts

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func netIdentity(now time.Time) RoomWorkloadIdentity {
	return RoomWorkloadIdentity{WorkloadID: "net-1", Kind: domain.KindRoomNet, RoomID: "room-1", ChannelID: "channel-1",
		SourceMemberID: "alice", TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 1, UnitID: "net-1/unit-1",
		Epoch: 2, Attempt: 1, WorkerID: "worker-1", ExpiresAt: now.Add(time.Hour)}
}

func netRuntime(identity RoomWorkloadIdentity) RoomNetRuntime {
	return RoomNetRuntime{SchemaVersion: RoomNetRuntimeSchema, WorkloadID: identity.WorkloadID, UnitID: identity.UnitID,
		Epoch: identity.Epoch, Attempt: identity.Attempt, WorkerID: identity.WorkerID, Capability: RoomNetDirectCapability,
		Transport: RoomNetQUICTransport, QUICAddress: "relay.example.net:4433", ALPN: RoomNetALPN,
		TLSCertificateSHA256: strings.Repeat("ab", 32), MaxDatagramBytes: 1313, ExpiresAt: identity.ExpiresAt,
		SourceAccessToken:  "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
		TargetAccessTokens: []RoomStreamTargetToken{{TargetMemberID: "bob", AccessToken: "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8"}}}
}

func TestRoomNetBoundsFitAFullMTUPacketRecord(t *testing.T) {
	if RoomNetMaxDatagramBytes != 1280+17+16 || RoomNetMinDatagramBytes != 33 {
		t.Fatalf("record bounds = %d..%d", RoomNetMinDatagramBytes, RoomNetMaxDatagramBytes)
	}
	if RoomPathProtocol(domain.KindRoomNet) != "room.net" || !IsLogicalRoomWorkloadKind(domain.KindRoomNet) {
		t.Fatal("room.net paths must use the room.net protocol (roomworkload.ProtocolForKind)")
	}
}

func TestRoomNetRuntimeValidatesAgainstThePair(t *testing.T) {
	now := time.Now().UTC()
	identity := netIdentity(now)
	if err := netRuntime(identity).Validate(identity, []string{"bob"}, now); err != nil {
		t.Fatalf("valid runtime refused: %v", err)
	}
	mutations := map[string]func(*RoomNetRuntime){
		"schema":         func(r *RoomNetRuntime) { r.SchemaVersion = "room-net-runtime/v2" },
		"capability":     func(r *RoomNetRuntime) { r.Capability = RoomStreamDirectCapability },
		"transport":      func(r *RoomNetRuntime) { r.Transport = RoomWorkerHTTPSTransport },
		"alpn":           func(r *RoomNetRuntime) { r.ALPN = "h3" },
		"address":        func(r *RoomNetRuntime) { r.QUICAddress = "relay.example.net" },
		"zero port":      func(r *RoomNetRuntime) { r.QUICAddress = "relay.example.net:0" },
		"padded port":    func(r *RoomNetRuntime) { r.QUICAddress = "relay.example.net:04433" },
		"url":            func(r *RoomNetRuntime) { r.QUICAddress = "https://relay.example.net:4433" },
		"unspecified v4": func(r *RoomNetRuntime) { r.QUICAddress = "0.0.0.0:4433" },
		"unspecified v6": func(r *RoomNetRuntime) { r.QUICAddress = "[::]:4433" },
		"fingerprint":    func(r *RoomNetRuntime) { r.TLSCertificateSHA256 = strings.Repeat("AB", 32) },
		"expiry":         func(r *RoomNetRuntime) { r.ExpiresAt = identity.ExpiresAt.Add(time.Second) },
		"epoch":          func(r *RoomNetRuntime) { r.Epoch = 1 },
		"no target":      func(r *RoomNetRuntime) { r.TargetAccessTokens = nil },
		"stranger":       func(r *RoomNetRuntime) { r.TargetAccessTokens[0].TargetMemberID = "carol" },
		"source as target": func(r *RoomNetRuntime) {
			r.TargetAccessTokens[0].TargetMemberID = "alice"
		},
		"same token":    func(r *RoomNetRuntime) { r.TargetAccessTokens[0].AccessToken = r.SourceAccessToken },
		"short token":   func(r *RoomNetRuntime) { r.SourceAccessToken = "short" },
		"datagram size": func(r *RoomNetRuntime) { r.MaxDatagramBytes = 1400 },
	}
	for name, mutate := range mutations {
		runtime := netRuntime(identity)
		runtime.TargetAccessTokens = append([]RoomStreamTargetToken(nil), runtime.TargetAccessTokens...)
		mutate(&runtime)
		if err := runtime.Validate(identity, []string{"bob"}, now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := netRuntime(identity).Validate(identity, []string{"bob", "carol"}, now); err == nil {
		t.Error("a runtime of three members was accepted")
	}
	runtime := netRuntime(identity)
	runtime.QUICAddress = "[2001:db8::1]:4433"
	if err := runtime.Validate(identity, []string{"bob"}, now); err != nil {
		t.Errorf("a bracketed IPv6 address was refused: %v", err)
	}
}

func TestNetProgressDetailsCarryARuntimeOrCounters(t *testing.T) {
	now := time.Now().UTC()
	runtime := netRuntime(netIdentity(now))
	encoded, _ := json.Marshal(NetProgressDetails{Runtime: &runtime})
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(encoded, &keys)
	if len(keys) != 1 || keys["runtime"] == nil {
		t.Fatalf("runtime report = %s", encoded)
	}
	progress := NewNetProgress(RoomNetCounters{SourceToTarget: RoomNetDirectionCounters{Packets: 2, Bytes: 200, Dropped: 1}},
		RoomNetTargetState{TargetMemberID: "bob", State: RoomNetTargetActive})
	encoded, _ = json.Marshal(progress)
	want := `{"source_to_target":{"packets":2,"bytes":200,"dropped":1},"target_to_source":{"packets":0,"bytes":0,"dropped":0},` +
		`"targets":[{"target_member_id":"bob","state":"active","reason":null}]}`
	if string(encoded) != want {
		t.Fatalf("counters report = %s", encoded)
	}
	encoded, _ = json.Marshal(NetResultDetails{TerminalReason: RoomNetWorkerFailed})
	if string(encoded) != `{"source_to_target":{"packets":0,"bytes":0,"dropped":0},"target_to_source":{"packets":0,"bytes":0,"dropped":0},"targets":[],"terminal_reason":"worker_failed"}` {
		t.Fatalf("result = %s", encoded)
	}
	encoded, _ = json.Marshal(NetStatusDetails{})
	if string(encoded) != `{"source_to_target":{"packets":0,"bytes":0,"dropped":0},"target_to_source":{"packets":0,"bytes":0,"dropped":0},"worker":{"source_to_target":{"packets":0,"bytes":0,"dropped":0},"target_to_source":{"packets":0,"bytes":0,"dropped":0}}}` {
		t.Fatalf("status = %s", encoded)
	}
}

func TestRoomNetProgressAndResultNameTheTarget(t *testing.T) {
	active := RoomNetTargetState{TargetMemberID: "bob", State: RoomNetTargetActive}
	if err := ValidateRoomNetProgress(NewNetProgress(RoomNetCounters{}, active), "bob"); err != nil {
		t.Fatal(err)
	}
	runtime := netRuntime(netIdentity(time.Now()))
	if err := ValidateRoomNetProgress(NetProgressDetails{Runtime: &runtime}, "bob"); err != nil {
		t.Fatal(err)
	}
	reason := "x"
	bad := map[string]NetProgressDetails{
		"other target":   NewNetProgress(RoomNetCounters{}, RoomNetTargetState{TargetMemberID: "carol", State: RoomNetTargetActive}),
		"unknown state":  NewNetProgress(RoomNetCounters{}, RoomNetTargetState{TargetMemberID: "bob", State: "idle"}),
		"empty reason":   NewNetProgress(RoomNetCounters{}, RoomNetTargetState{TargetMemberID: "bob", State: RoomNetTargetActive, Reason: new(string)}),
		"negative":       NewNetProgress(RoomNetCounters{TargetToSource: RoomNetDirectionCounters{Bytes: -1}}, active),
		"one direction":  {SourceToTarget: &RoomNetDirectionCounters{}, Targets: []RoomNetTargetState{active}},
		"runtime + more": {Runtime: &runtime, Targets: []RoomNetTargetState{active}},
	}
	bad["no target"] = NetProgressDetails{SourceToTarget: &RoomNetDirectionCounters{}, TargetToSource: &RoomNetDirectionCounters{}}
	bad["long reason"] = NewNetProgress(RoomNetCounters{}, RoomNetTargetState{TargetMemberID: "bob", State: RoomNetTargetActive,
		Reason: func() *string { value := strings.Repeat(reason, 513); return &value }()})
	for name, details := range bad {
		if err := ValidateRoomNetProgress(details, "bob"); err == nil {
			t.Errorf("progress %s: accepted", name)
		}
	}
	if err := ValidateRoomNetResult(NetResultDetails{TerminalReason: RoomNetExpired}, "bob"); err != nil {
		t.Fatalf("an orchestrator-settled result was refused: %v", err)
	}
	for _, terminal := range []string{"idle", "member_lost", ""} {
		if err := ValidateRoomNetResult(NetResultDetails{TerminalReason: terminal}, "bob"); err == nil {
			t.Errorf("terminal reason %q accepted", terminal)
		}
	}
	two := NetResultDetails{TerminalReason: RoomNetEnded, Targets: []RoomNetTargetState{active, active}}
	if err := ValidateRoomNetResult(two, "bob"); err == nil {
		t.Error("two targets accepted")
	}
}

func TestNetUnitDetailsValidate(t *testing.T) {
	valid := NetUnitDetails{SessionID: "rnet_1", Protocol: RoomNetDatagramProtocol, HeartbeatTimeoutMS: 30_000,
		MemberRegions: []string{"weur", "weur"}}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, details := range map[string]NetUnitDetails{
		"session":        {Protocol: RoomNetDatagramProtocol, HeartbeatTimeoutMS: 30_000},
		"protocol":       {SessionID: "s", Protocol: "x", HeartbeatTimeoutMS: 30_000},
		"heartbeat low":  {SessionID: "s", Protocol: RoomNetDatagramProtocol, HeartbeatTimeoutMS: 2_999},
		"heartbeat high": {SessionID: "s", Protocol: RoomNetDatagramProtocol, HeartbeatTimeoutMS: 300_001},
		"regions":        {SessionID: "s", Protocol: RoomNetDatagramProtocol, HeartbeatTimeoutMS: 30_000, MemberRegions: []string{"weur", "enam", "apac"}},
		"region value":   {SessionID: "s", Protocol: RoomNetDatagramProtocol, HeartbeatTimeoutMS: 30_000, MemberRegions: []string{"europe"}},
	} {
		if err := details.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
