package roomworkloads

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func netDefinition(now time.Time, targets ...string) genericDefinition[contracts.NetUnitDetails] {
	identity := contracts.RoomWorkloadIdentity{WorkloadID: "net-1", Kind: domain.KindRoomNet, RoomID: "room-1",
		ChannelID: "channel-1", SourceMemberID: "alice", TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 1,
		UnitID: "unit-1", Epoch: 2, Attempt: 1, ExpiresAt: now.Add(time.Hour)}
	definition := contracts.RoomWorkloadDefinition[contracts.NetUnitDetails]{Schema: contracts.RoomWorkloadSchema,
		Identity: identity, Source: contracts.RoomPathIntent{PathID: "unit-1/source", Role: "source"},
		RequiredCapacity: contracts.RoomCapacityRequirement{Capability: contracts.RoomNetDirectCapability, Units: 1},
		Resources:        domain.Resources{Connections: 1, Streams: 1},
		Details: contracts.NetUnitDetails{SessionID: "net-1", Protocol: contracts.RoomNetDatagramProtocol,
			HeartbeatTimeoutMS: 30_000, MemberRegions: []string{"weur", "enam"}}}
	for _, member := range targets {
		definition.Targets = append(definition.Targets, contracts.RoomInternalTarget{MemberID: member,
			Path: contracts.RoomPathIntent{PathID: "unit-1/target/" + member, Role: "target", TargetMemberID: member}})
	}
	return genericDefinition[contracts.NetUnitDetails]{Workload: definition}
}

func netRuntime(identity contracts.RoomWorkloadIdentity) contracts.RoomNetRuntime {
	return contracts.RoomNetRuntime{SchemaVersion: contracts.RoomNetRuntimeSchema, WorkloadID: identity.WorkloadID,
		UnitID: identity.UnitID, Epoch: identity.Epoch, Attempt: identity.Attempt, WorkerID: identity.WorkerID,
		Capability: contracts.RoomNetDirectCapability, Transport: contracts.RoomNetQUICTransport,
		QUICAddress: "203.0.113.5:9443", ALPN: contracts.RoomNetALPN, TLSCertificateSHA256: strings.Repeat("ab", 32),
		MaxDatagramBytes: contracts.RoomNetMaxDatagramBytes, ExpiresAt: identity.ExpiresAt,
		SourceAccessToken:  testToken(1),
		TargetAccessTokens: []contracts.RoomStreamTargetToken{{TargetMemberID: "bob", AccessToken: testToken(2)}}}
}

var testNetCounters = contracts.RoomNetCounters{SourceToTarget: contracts.RoomNetDirectionCounters{Packets: 3, Bytes: 300},
	TargetToSource: contracts.RoomNetDirectionCounters{Packets: 1, Bytes: 100, Dropped: 2}}

func netCounters(target string) contracts.NetProgressDetails {
	return contracts.NewNetProgress(testNetCounters, contracts.RoomNetTargetState{TargetMemberID: target,
		State: contracts.RoomNetTargetActive})
}

func netDispatcher(t *testing.T, now time.Time) (*dispatch.Service, *registry.Registry) {
	t.Helper()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: time.Now}, workers,
		idleControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	return dispatcher, workers
}

func TestNetStrategyAdmitsOnlyOnePairPerHourLease(t *testing.T) {
	now := time.Now().UTC()
	strategy := newNetStrategy(nil)
	valid := netDefinition(now, "bob")
	if err := strategy.ValidateDefinition(valid, now); err != nil {
		t.Fatal(err)
	}
	type workload = contracts.RoomWorkloadDefinition[contracts.NetUnitDetails]
	cases := map[string]func(*workload){
		"relay capacity":     func(value *workload) { value.RequiredCapacity.Capability = "room.net" },
		"two capacity units": func(value *workload) { value.RequiredCapacity.Units = 2 },
		"two targets": func(value *workload) {
			value.Targets = append(value.Targets, contracts.RoomInternalTarget{MemberID: "carol",
				Path: contracts.RoomPathIntent{PathID: "unit-1/target/carol", Role: "target", TargetMemberID: "carol"}})
		},
		"the source as target": func(value *workload) {
			value.Targets = []contracts.RoomInternalTarget{{MemberID: "alice",
				Path: contracts.RoomPathIntent{PathID: "unit-1/target/alice", Role: "target", TargetMemberID: "alice"}}}
		},
		"two-hour lease": func(value *workload) { value.Identity.ExpiresAt = now.Add(2 * time.Hour) },
		"other protocol": func(value *workload) { value.Details.Protocol = "raw-ip" },
		"no heartbeat":   func(value *workload) { value.Details.HeartbeatTimeoutMS = 0 },
		"no session":     func(value *workload) { value.Details.SessionID = "" },
		"unknown region": func(value *workload) { value.Details.MemberRegions = []string{"moon"} },
		"another kind":   func(value *workload) { value.Identity.Kind = domain.KindRoomStream },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			value := netDefinition(now, "bob")
			mutate(&value.Workload)
			if err := strategy.ValidateDefinition(value, now); err == nil {
				t.Fatal("Orchestrator admitted a relay outside room.net.direct.v1")
			}
		})
	}
	unit := genericUnit[contracts.NetUnitDetails]{ID: "unit-1", Unit: valid.Workload}
	if got := strategy.RequiredCapabilities(valid, unit); !slices.Equal(got, []string{"room.net", contracts.RoomNetDirectCapability}) {
		t.Fatalf("required capabilities %v", got)
	}
	if resources := strategy.Resources(valid, unit); resources.MemoryBytes != 4<<20 || resources.Connections != 2 || resources.Streams != 2 {
		t.Fatalf("relay resources %+v", resources)
	}
	if strategy.DispatchSource() != dispatch.SourceRoomNet {
		t.Fatalf("dispatch source %s", strategy.DispatchSource())
	}
}

func TestNetDetailsAreRuntimeOnlyOrCounters(t *testing.T) {
	runtime := netRuntime(netDefinition(time.Now()).Workload.Identity)
	counters := netCounters("bob")
	completed := []contracts.RoomNetTargetState{{TargetMemberID: "bob", State: contracts.RoomNetTargetCompleted}}
	valid := []any{
		contracts.NetProgressDetails{Runtime: &runtime},
		counters,
		contracts.NetResultDetails{RoomNetCounters: testNetCounters, Targets: completed, TerminalReason: contracts.RoomNetEnded},
		contracts.NetResultDetails{TerminalReason: contracts.RoomNetWorkerFailed},
	}
	for _, value := range valid {
		if err := validateDetails(value); err != nil {
			t.Fatalf("%+v rejected: %v", value, err)
		}
	}
	invalid := map[string]any{
		"runtime with counters": contracts.NetProgressDetails{SourceToTarget: counters.SourceToTarget, Runtime: &runtime},
		"empty progress":        contracts.NetProgressDetails{},
		"one direction":         contracts.NetProgressDetails{SourceToTarget: counters.SourceToTarget, Targets: counters.Targets},
		"no target":             contracts.NetProgressDetails{SourceToTarget: counters.SourceToTarget, TargetToSource: counters.TargetToSource},
		"negative bytes": contracts.NewNetProgress(contracts.RoomNetCounters{SourceToTarget: contracts.RoomNetDirectionCounters{Bytes: -1}},
			counters.Targets[0]),
		"stream terminal reason": contracts.NetResultDetails{TerminalReason: "source_lost"},
		"idle terminal reason":   contracts.NetResultDetails{TerminalReason: "idle"},
	}
	for name, value := range invalid {
		if err := validateDetails(value); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	failed, err := failedResultDetails[contracts.NetResultDetails](domain.KindRoomNet, netDefinition(time.Now(), "bob").Workload,
		"worker exited", contracts.RoomNetWorkerFailed)
	if err != nil || string(failed) != `{"source_to_target":{"packets":0,"bytes":0,"dropped":0},`+
		`"target_to_source":{"packets":0,"bytes":0,"dropped":0},"targets":[],"terminal_reason":"worker_failed"}` {
		t.Fatalf("synthesized failure %s err=%v", failed, err)
	}
}

func TestNetRuntimeProgressBecomesAnAnnouncement(t *testing.T) {
	now := time.Now().UTC()
	definition := netDefinition(now, "bob")
	identity := definition.Workload.Identity
	identity.WorkerID = "worker-1"
	attempt := genericAttempt[contracts.NetUnitDetails, contracts.NetResultDetails]{WorkerID: "worker-1",
		WorkloadKey: "room-workload-1/epoch-2-attempt-1"}
	progressFor := func(details any) domain.Progress {
		encoded, _ := json.Marshal(details)
		return domain.Progress{WorkloadID: "room-workload-1", AttemptID: "epoch-2-attempt-1", ObservedAt: now,
			Outputs: map[string]string{"room_progress_details": string(encoded)}}
	}
	strategy := newNetStrategy(nil)
	runtime := netRuntime(identity)
	validated, err := strategy.ValidateProgress(definition, attempt, progressFor(contracts.NetProgressDetails{Runtime: &runtime}))
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*contracts.RoomNetRuntime){
		"foreign member":   func(value *contracts.RoomNetRuntime) { value.TargetAccessTokens[0].TargetMemberID = "mallory" },
		"no target token":  func(value *contracts.RoomNetRuntime) { value.TargetAccessTokens = nil },
		"other worker":     func(value *contracts.RoomNetRuntime) { value.WorkerID = "worker-2" },
		"beyond the lease": func(value *contracts.RoomNetRuntime) { value.ExpiresAt = identity.ExpiresAt.Add(time.Second) },
		"no port":          func(value *contracts.RoomNetRuntime) { value.QUICAddress = "203.0.113.5" },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := netRuntime(identity)
			mutate(&candidate)
			if _, err := strategy.ValidateProgress(definition, attempt, progressFor(contracts.NetProgressDetails{Runtime: &candidate})); err == nil {
				t.Fatal("invalid relay runtime was accepted")
			}
		})
	}
	if _, err := strategy.ValidateProgress(definition, attempt, progressFor(netCounters("mallory"))); err == nil {
		t.Fatal("the state of a member outside the pair was accepted")
	}
	sink := &recordingSink{}
	manager := &Manager{now: time.Now, sink: sink}
	deliver := progressSink[contracts.NetUnitDetails, contracts.NetResultDetails]{manager: manager}
	if err := deliver.DeliverRoomWorkloadProgress(context.Background(), validated); err != nil {
		t.Fatal(err)
	}
	if len(sink.progress) != 0 || len(sink.runtimes) != 1 {
		t.Fatalf("runtime progress forwarded=%d announced=%d", len(sink.progress), len(sink.runtimes))
	}
	announcement := sink.runtimes[0]
	var announced contracts.RoomNetRuntime
	if err := json.Unmarshal(announcement.Runtime, &announced); err != nil {
		t.Fatal(err)
	}
	if announcement.Kind != domain.KindRoomNet || announcement.Epoch != 2 || announcement.WorkerID != "worker-1" ||
		announced.QUICAddress != runtime.QUICAddress || announced.SourceAccessToken == "" || len(announced.TargetAccessTokens) != 1 {
		t.Fatalf("announcement %+v runtime %+v", announcement, announced)
	}
	counters, err := strategy.ValidateProgress(definition, attempt, progressFor(netCounters("bob")))
	if err != nil {
		t.Fatal(err)
	}
	if err := deliver.DeliverRoomWorkloadProgress(context.Background(), counters); err != nil {
		t.Fatal(err)
	}
	if len(sink.progress) != 1 || len(sink.runtimes) != 1 || !strings.Contains(string(sink.progress[0].Details), `"source_to_target"`) {
		t.Fatalf("counters forwarded=%d announced=%d", len(sink.progress), len(sink.runtimes))
	}
}

func TestNetPlacementPrefersWorkersNearThePair(t *testing.T) {
	now := time.Now().UTC()
	dispatcher, workers := netDispatcher(t, now)
	for _, worker := range []struct {
		id, region   string
		capabilities []string
	}{
		{"worker-stream", "weur", []string{"room.stream", contracts.RoomStreamDirectCapability}},

		{"worker-far", "nyc3", []string{"room.net", contracts.RoomNetDirectCapability}},
		{"worker-near", "fra1", []string{"room.net", contracts.RoomNetDirectCapability}},
	} {
		if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: worker.id,
			NodeID: "node-" + worker.id, Status: "active"}, now); err != nil {
			t.Fatal(err)
		}
		bandwidth := int64(100)
		if worker.id == "worker-far" {
			bandwidth = 1000
		}
		observation := orchestratordomain.WorkerObservation{WorkerID: worker.id, NodeID: "node-" + worker.id,
			Region: worker.region, Status: "active", Capabilities: worker.capabilities, ObservedAt: now,
			Available: domain.Resources{BandwidthMbps: bandwidth, MemoryBytes: 1 << 30, Connections: 100, Streams: 100}}
		if worker.id == "worker-near" {
			claim := "weur"
			observation.Media = &mediacontracts.WorkerCapacity{WorkerID: worker.id, RegionClaim: &claim}
		}
		if err := workers.UpdateObservation(observation, now); err != nil {
			t.Fatal(err)
		}
	}
	strategy := newNetStrategy(dispatcher)
	definition := netDefinition(now, "bob")
	unit := genericUnit[contracts.NetUnitDetails]{ID: "unit-1", Unit: definition.Workload}
	required, resources := strategy.RequiredCapabilities(definition, unit), strategy.Resources(definition, unit)
	placement, err := strategy.Place(definition, unit, required, resources, nil)
	if err != nil || placement.WorkerID != "worker-near" {
		t.Fatalf("placement %+v err=%v, want worker-near", placement, err)
	}
	if placement, err = strategy.Place(definition, unit, required, resources, []string{"worker-near"}); err != nil ||
		placement.WorkerID != "worker-far" {
		t.Fatalf("placement without worker-near %+v err=%v", placement, err)
	}
	definition.Workload.Details.MemberRegions = nil
	if placement, err = strategy.Place(definition, unit, required, resources, nil); err != nil || placement.WorkerID != "worker-far" {
		t.Fatalf("placement without regions %+v err=%v, want the most free Worker", placement, err)
	}
}

func TestNetOfferIsDecodedAndRefusedWithoutAWorker(t *testing.T) {
	now := time.Now().UTC()
	dispatcher, _ := netDispatcher(t, now)
	manager, err := OpenManager(t.TempDir(), dispatcher)
	if err != nil {
		t.Fatal(err)
	}
	sink := &refusalSink{}
	manager.RegisterSink(sink)
	authorization := func(path, role, member string) contracts.RoomPathAuthorization {
		return contracts.RoomPathAuthorization{PathID: path, Role: role, TargetMemberID: member, Protocol: contracts.RoomNetPathProtocol,
			ExpiresAt: now.Add(time.Hour), CoordinatorSignature: "signature"}
	}
	offer := func(details map[string]any) []byte {
		encoded, _ := json.Marshal(contracts.RoomWorkloadOfferWire[map[string]any]{Type: contracts.RoomWorkloadOffer,
			SchemaVersion: contracts.RoomWorkloadSchema, Kind: domain.KindRoomNet, WorkloadID: "net-1", RoomID: "room-1",
			ChannelID: "channel-1", SourceMemberID: "alice", AuthorizationEpoch: 1, PlanEpoch: 1, UnitID: "unit-1", Epoch: 1, Attempt: 1,
			RequiredCapacity:    contracts.RoomCapacityRequirement{Capability: contracts.RoomNetDirectCapability, Units: 1},
			DestinationSnapshot: contracts.RoomDestinationSnapshot{SnapshotVersion: 1, Targets: []contracts.RoomWireTarget{{MemberID: "bob"}}},
			PathAuthorizations: contracts.RoomPathAuthorizations{Source: authorization("unit-1/epoch-1/attempt-1/source", "source", ""),
				Targets: []contracts.RoomPathAuthorization{authorization("unit-1/epoch-1/attempt-1/target/bob", "target", "bob")}},
			OfferExpiresAt: now.Add(time.Hour), Details: details})
		return encoded
	}
	if err := manager.Submit(context.Background(), offer(map[string]any{"session_id": "net-1",
		"protocol": contracts.RoomNetDatagramProtocol})); err == nil || !strings.Contains(err.Error(), "heartbeat_timeout_ms") {
		t.Fatalf("an offer without heartbeat_timeout_ms: %v", err)
	}
	if err := manager.Submit(context.Background(), offer(map[string]any{"session_id": "net-1", "protocol": contracts.RoomNetDatagramProtocol,
		"idle_timeout_ms": 60_000})); err == nil {
		t.Fatal("an offer with idle_timeout_ms was accepted")
	}
	if err := manager.Submit(context.Background(), offer(map[string]any{"session_id": "net-1", "protocol": contracts.RoomNetDatagramProtocol,
		"heartbeat_timeout_ms": 30_000, "member_regions": []string{"weur"}, "mtu": 9000})); err == nil {
		t.Fatal("an offer with an unknown detail was accepted")
	}
	if err := manager.Submit(context.Background(), offer(map[string]any{"session_id": "net-1", "protocol": contracts.RoomNetDatagramProtocol,
		"heartbeat_timeout_ms": 30_000})); err != nil {
		t.Fatalf("a valid room.net offer without member regions: %v", err)
	}
	if err := manager.Submit(context.Background(), offer(map[string]any{"session_id": "net-2", "protocol": contracts.RoomNetDatagramProtocol,
		"heartbeat_timeout_ms": 30_000, "member_regions": []string{"weur", "enam"}})); err != nil {
		t.Fatalf("a valid room.net offer: %v", err)
	}
	if len(sink.results) != 2 {
		t.Fatalf("provisioning results %+v", sink.results)
	}
	for _, result := range sink.results {
		if result.Kind != domain.KindRoomNet || result.Admitted || *result.Reason != contracts.RoomWorkloadRefusedNoCapacity {
			t.Fatalf("provisioning result %+v", result)
		}
	}
	if manager.CapacityCapabilityAvailable(domain.KindRoomNet, contracts.RoomNetDirectCapability) {
		t.Fatal("room.net.direct.v1 is not available without a Worker and a provisioner")
	}
}

func TestNetResultStatusReportsCountersAndTheTarget(t *testing.T) {
	now := time.Now().UTC()
	dispatcher, _ := netDispatcher(t, now)
	manager, err := OpenManager(t.TempDir(), dispatcher)
	if err != nil {
		t.Fatal(err)
	}
	joinTimeout := contracts.RoomNetReasonTargetJoinTimeout
	status := func(state contracts.RoomLifecycleState, terminal string, targets ...contracts.RoomNetTargetState) resultStatus {
		encoded, _ := json.Marshal(contracts.NetResultDetails{RoomNetCounters: testNetCounters, Targets: targets,
			TerminalReason: terminal})
		return manager.resultStatus(contracts.RoomGenericResult{Identity: contracts.RoomWorkloadIdentity{Kind: domain.KindRoomNet},
			State: state, Details: encoded})
	}
	completed := contracts.RoomNetTargetState{TargetMemberID: "bob", State: contracts.RoomNetTargetCompleted}
	expired := status(contracts.RoomCompleted, contracts.RoomNetExpired, completed)
	if expired.state != contracts.RoomExpired ||
		expired.details != (contracts.NetStatusDetails{RoomNetCounters: testNetCounters, Worker: testNetCounters}) ||
		len(expired.destinations) != 1 || expired.destinations[0].Status != contracts.DestinationCompleted {
		t.Fatalf("expired status %+v", expired)
	}
	if ended := status(contracts.RoomCompleted, contracts.RoomNetEnded, completed); ended.state != contracts.RoomCompleted {
		t.Fatalf("ended status %+v", ended)
	}
	alone := status(contracts.RoomCompleted, contracts.RoomNetEnded,
		contracts.RoomNetTargetState{TargetMemberID: "bob", State: contracts.RoomNetTargetDropped, Reason: &joinTimeout})
	if alone.state != contracts.RoomPartial || alone.destinations[0].Status != contracts.DestinationDropped ||
		*alone.destinations[0].Reason != joinTimeout {
		t.Fatalf("a relay whose target never joined %+v", alone)
	}
	if lost := status(contracts.RoomFailed, contracts.RoomNetWorkerFailed); lost.state != contracts.RoomFailed {
		t.Fatalf("lost status %+v", lost)
	}
}
