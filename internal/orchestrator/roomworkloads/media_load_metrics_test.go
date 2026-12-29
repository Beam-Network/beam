package roomworkloads

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestNodeAssignmentsAskForLoadMetricsOnlyFromWorkersListingTheFeature(t *testing.T) {
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: time.Now}, workers,
		&cancelRecordingControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	observe := func(workerID string, media *mediacontracts.WorkerCapacity) {
		t.Helper()
		if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: workerID,
			NodeID: "node-" + workerID, Status: "active"}, now); err != nil {
			t.Fatal(err)
		}
		if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: workerID, NodeID: "node-" + workerID,
			Status: "active", Capabilities: []string{"room.media"}, ObservedAt: now, Media: media}, now); err != nil {
			t.Fatal(err)
		}
	}
	capacity := func(workerID string, features ...string) *mediacontracts.WorkerCapacity {
		return &mediacontracts.WorkerCapacity{WorkerID: workerID, Roles: []string{"media.edge"}, Features: features}
	}
	observe("worker-current", capacity("worker-current", mediacontracts.WorkerFeatureMediaRecord, contracts.MediaWorkerFeatureLoadMetrics))
	observe("worker-older", capacity("worker-older", mediacontracts.WorkerFeatureMediaRecord))
	observe("worker-restarting", nil)

	identity := contracts.RoomWorkloadIdentity{WorkloadID: "mwl_edge-1", Kind: domain.KindRoomMedia, RoomID: "room-1",
		ChannelID: "msn_session", SourceMemberID: "media:project", TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 1,
		UnitID: "mwl_edge-1:unit", Epoch: 1, Attempt: 1, ExpiresAt: now.Add(time.Hour)}
	source := contracts.RoomPathIntent{PathID: "mwl_edge-1:unit/epoch-1/attempt-1/source", Role: "source"}
	definition := func(profile string) genericDefinition[contracts.MediaUnitDetails] {
		details := contracts.MediaUnitDetails{SessionID: "msn_session", Profile: profile}
		if contracts.IsRoomMediaNodeProfile(profile) {
			details.NodeID, details.Role = "edge-1", mediacontracts.RoleEdge
		}
		return genericDefinition[contracts.MediaUnitDetails]{Workload: contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{
			Schema: contracts.RoomWorkloadSchema, Identity: identity, Source: source,
			RequiredCapacity: contracts.RoomCapacityRequirement{Capability: "room.media.edge.v1", Units: 1}, Details: details}}
	}
	assigned := func(strategy MediaStrategy, profile, workerID string) (bool, bool) {
		t.Helper()
		spec, err := strategy.BuildWorkerSpec(definition(profile), genericAttempt[contracts.MediaUnitDetails, contracts.MediaResultDetails]{
			WorkerID: workerID, Source: genericPath{Credential: &contracts.RoomPathLease{PathID: source.PathID, Role: "source"}}}, now)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(spec.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		value, present := fields["load_metrics"]
		return present, string(value) == "true"
	}

	placed := newMediaStrategyWith(newMediaNodes(dispatcher, time.Now))
	for _, test := range []struct {
		strategy MediaStrategy
		profile  string
		workerID string
		want     bool
	}{
		{placed, mediacontracts.ProfileEdgeHTTPV1, "worker-current", true},
		{placed, mediacontracts.ProfileEdgeHTTPV1, "worker-older", false},
		{placed, mediacontracts.ProfileEdgeHTTPV1, "worker-restarting", false},
		{placed, mediacontracts.ProfileEdgeHTTPV1, "worker-unknown", false},
		{placed, contracts.RoomMediaWebRTCWorkerProfile, "worker-current", false},
		{newMediaStrategy(), mediacontracts.ProfileEdgeHTTPV1, "worker-current", false},
	} {
		present, asked := assigned(test.strategy, test.profile, test.workerID)
		if asked != test.want || present != test.want {
			t.Fatalf("%s on %s: load_metrics present %v, true %v; want %v", test.profile, test.workerID, present, asked, test.want)
		}
	}

	observe("worker-older", capacity("worker-older", contracts.MediaWorkerFeatureLoadMetrics))
	if _, asked := assigned(placed, mediacontracts.ProfileEdgeHTTPV1, "worker-older"); !asked {
		t.Fatal("an upgraded Worker's assignment does not ask for node metrics")
	}
}

func TestNodeMetricsReachOnlyACoreThatReadsThem(t *testing.T) {
	now := time.Now().UTC()
	identity := contracts.RoomWorkloadIdentity{WorkloadID: "mwl_edge-1", Kind: domain.KindRoomMedia, RoomID: "room-1",
		ChannelID: "msn_session", SourceMemberID: "media:project", TargetSnapshot: 1, AuthorizationEpoch: 1, PlanEpoch: 1,
		UnitID: "mwl_edge-1:unit", Epoch: 1, Attempt: 1, ExpiresAt: now.Add(time.Hour)}
	details := contracts.MediaUnitDetails{SessionID: "msn_session", Profile: mediacontracts.ProfileEdgeHTTPV1}
	details.NodeID, details.Role = "edge-1", mediacontracts.RoleEdge
	definition := genericDefinition[contracts.MediaUnitDetails]{Workload: contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{
		Schema: contracts.RoomWorkloadSchema, Identity: identity,
		Source:           contracts.RoomPathIntent{PathID: "mwl_edge-1:unit/epoch-1/attempt-1/source", Role: "source"},
		RequiredCapacity: contracts.RoomCapacityRequirement{Capability: "room.media.edge.v1", Units: 1}, Details: details}}
	attempt := genericAttempt[contracts.MediaUnitDetails, contracts.MediaResultDetails]{WorkerID: "worker-1",
		WorkloadKey: "room-workload-1/epoch-1-attempt-1"}
	hits, misses := int64(90), int64(10)
	reported, err := json.Marshal(contracts.MediaProgressDetails{Sequence: 4, Tracks: []contracts.MediaTrackCounters{},
		Load: &mediacontracts.NodeLoad{Subscribers: 21, EgressBPS: 9_000_000, CPURatio: 0.25, CacheHits: &hits, CacheMisses: &misses}})
	if err != nil {
		t.Fatal(err)
	}
	forwarded := func(strategy MediaStrategy) map[string]json.RawMessage {
		t.Helper()
		validated, err := strategy.ValidateProgress(definition, attempt, domain.Progress{WorkloadID: "room-workload-1",
			AttemptID: "epoch-1-attempt-1", ObservedAt: now, Outputs: map[string]string{"room_progress_details": string(reported)}})
		if err != nil {
			t.Fatal(err)
		}
		var sent struct {
			Sequence uint64                     `json:"sequence"`
			Load     map[string]json.RawMessage `json:"load"`
		}
		if err := json.Unmarshal(validated.Details, &sent); err != nil {
			t.Fatal(err)
		}
		if sent.Sequence != 4 || string(sent.Load["subscribers"]) != "21" || string(sent.Load["egress_bps"]) != "9000000" ||
			string(sent.Load["cpu_ratio"]) != "0.25" {
			t.Fatalf("forwarded progress %s lost its counters or load", validated.Details)
		}
		return sent.Load
	}

	nodes := newMediaNodes(nil, time.Now)
	manager := &Manager{mediaNodes: nodes}
	strategy := newMediaStrategyWith(nodes)
	for _, test := range []struct {
		name      string
		strategy  MediaStrategy
		coreReads bool
		want      bool
	}{
		{"before a capacity report showed it", strategy, false, false},
		{"a Core that reads them", strategy, true, true},
		{"a Core that refused them", strategy, false, false},
		{"a strategy without media nodes", newMediaStrategy(), true, false},
	} {
		manager.SetCoreReadsLoadMetrics(test.coreReads)
		load := forwarded(test.strategy)
		_, hitsSent := load["cache_hits"]
		_, missesSent := load["cache_misses"]
		if hitsSent != test.want || missesSent != test.want {
			encoded, _ := json.Marshal(load)
			t.Fatalf("%s: forwarded load %s, node metrics sent %v, want %v", test.name, encoded, hitsSent, test.want)
		}
	}
}
