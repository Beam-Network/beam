//go:build unix

package lanes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestCrossWorkerStreamWaitsForTheMessageNamingItsSender(t *testing.T) {
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, second := newCircuitWorker(t, ctx, "worker_1"), newCircuitWorker(t, ctx, "worker_2")
	holder := map[string]*circuitWorker{"s0": first, "s1": first, "s2": second, "s3": second}
	shard := map[string]int{"s0": 0, "s1": 1, "s2": 0, "s3": 1}
	seats := []string{"s0", "s1", "s2", "s3"}

	token, _ := circuit.NewToken()
	plan := circuit.Plan{CircuitID: pipelineCircuit, WorkloadID: pipelineCircuit, PlanVersion: 1, Token: token, IssuedAt: time.Now(),
		ExpiresAt: time.Now().Add(time.Hour)}
	for _, worker := range []*circuitWorker{first, second} {
		plan.Peers = append(plan.Peers, circuit.Peer{WorkerID: worker.identity.WorkerID, NodeID: worker.identity.NodeID, Endpoint: worker.endpoint})
	}
	for _, worker := range []*circuitWorker{first, second} {
		if err := worker.service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}

	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	laneSeeds := map[*circuitWorker][]byte{}
	for _, worker := range []*circuitWorker{first, second} {
		seed := make([]byte, ed25519.SeedSize)
		_, _ = rand.Read(seed)
		laneSeeds[worker] = seed
	}
	laneKey := func(worker *circuitWorker) string {
		return base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(laneSeeds[worker]).Public().(ed25519.PublicKey))
	}
	lane := func(rule runcontrol.PairRule, chooser runcontrol.StreamChooser) runcontrol.StreamLane {
		return runcontrol.StreamLane{From: "stage", To: "stage", Mode: "frames", Pair: rule, Choose: chooser, FrameMaxBytes: 4096, WindowFrames: 8,
			ResumeSeconds: 10, Class: "latency", Relay: "refused", Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 256, EverySeconds: 30}}
	}
	offer := runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes: map[string]runcontrol.StreamLane{
			pipelineForward:  lane(runcontrol.PairRule{Shard: "next"}, runcontrol.StreamChooser{Kind: "least-loaded"}),
			pipelineBackward: lane(runcontrol.PairRule{Reverse: pipelineForward}, runcontrol.StreamChooser{Kind: "path", Lane: pipelineForward}),
		},
		Limits: &runcontrol.StreamLimits{Lanes: 2, Degree: 2}}

	directory := runcontrol.RunDirectory{Schema: runcontrol.RunDirectorySchema, RunID: pipelineRun, Epoch: 1, Shards: map[string]int64{"stage": 2}}
	for _, seat := range seats {
		value := int64(shard[seat])
		directory.Seats = append(directory.Seats, runcontrol.DirectorySeat{SeatID: seat, Role: "stage", Shard: &value,
			Range: &[2]int64{value, value + 1}, Groups: map[string]string{}, Holder: "orchestrator"})
	}
	rules := map[string]runcontrol.LaneRule{}
	for name, spec := range offer.Lanes {
		rules[name] = runcontrol.LaneRule{From: spec.From, To: spec.To, Pair: spec.Pair}
	}

	grantsOf := map[string][]any{}
	named := map[string]map[string]bool{}
	for _, seat := range seats {
		named[seat] = map[string]bool{seat: true}
	}
	for _, name := range []string{pipelineBackward, pipelineForward} {
		for _, pair := range runcontrol.LanePairs(directory.LaneDirectory(), rules, name) {
			grant := runstream.SignGrant(runstream.PairGrant{RunID: pipelineRun, Epoch: 1, Lane: name, FromSeat: pair.From, ToSeat: pair.To,
				Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", engine)
			encoded := map[string]any{"type": "pair_grant", "run_id": pipelineRun, "epoch": 1, "lane": name, "from_seat": pair.From,
				"to_seat": pair.To, "carrier": "circuit", "not_after": grant.NotAfter, "engine_key_id": "engine_k", "signature": grant.Signature}
			for _, seat := range []string{pair.From, pair.To} {
				grantsOf[seat] = append(grantsOf[seat], encoded)
				named[seat][pair.From], named[seat][pair.To] = true, true
			}
		}
	}
	directoryRef := computetest.NewDirectoryServer(t).Put(t, pipelineRun, directory)

	programs := map[string]*pipelineProgram{}
	for _, seat := range seats {
		worker := holder[seat]
		attempt := "att_" + seat
		workspace := runseat.WorkspaceDirectory(worker.scratch, attempt)
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := worker.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: pipelineRun, SeatID: seat, AttemptID: attempt, Workspace: workspace,
			Streams: runseat.Streams{SeatOfferStreams: offer, LaneKey: hex.EncodeToString(laneSeeds[worker])}}); err != nil {
			t.Fatal(err)
		}
		programs[seat] = connectPipelineProgram(t, seat, workspace)
	}
	apply := func(seat string) {
		worker := holder[seat]
		encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_" + seat,
			"run_id": pipelineRun, "seat_id": seat, "epoch": 1, "directory": directoryRef, "grants": grantsOf[seat]})
		value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
		if err != nil {
			t.Error(err)
			return
		}
		peers := map[string]runseat.LanePeer{}
		for other := range named[seat] {
			peers[other] = runseat.LanePeer{NodeID: holder[other].identity.NodeID, LaneKey: laneKey(holder[other])}
		}
		if err := worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: pipelineRun, SeatID: seat, AttemptID: "att_" + seat,
			Streams: *value.(*runcontrol.SeatStreams), Peers: peers, Circuit: pipelineCircuit}); err != nil {
			t.Error(err)
		}
	}
	if names := keys(named["s3"]); !sortedEqual(names, []string{"s0", "s2", "s3"}) {
		t.Fatalf("s3's message names %v", names)
	}
	for _, seat := range []string{"s0", "s1", "s2"} {
		apply(seat)
	}

	results := make(chan error, len(seats))
	for index, seat := range seats {
		upstream, downstream := []string{}, []string{}
		for _, other := range seats {
			switch shard[other] - shard[seat] {
			case -1:
				upstream = append(upstream, other)
			case 1:
				downstream = append(downstream, other)
			}
		}
		go func() { results <- programs[seat].round(index/2, shard[seat], upstream, downstream) }()
	}
	time.Sleep(500 * time.Millisecond)
	apply("s3")
	var failures []error
	for range seats {
		if err := <-results; err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		t.Fatalf("round 1 did not end on every seat: %v", failures)
	}

	dialer, accepter := first, second
	if second.identity.NodeID < first.identity.NodeID {
		dialer, accepter = second, first
	}
	text := logs.String()
	for _, line := range []string{
		"run " + pipelineRun + " lanes: seat s3 applied the directory of epoch 1: ",
		"with other Workers' seats (circuit); run circuit " + pipelineCircuit,
		"lanes: dials node " + accepter.identity.NodeID + " for the circuit link",
		"lanes: waits for node " + dialer.identity.NodeID + " to dial the circuit link",
		"lanes: circuit link with node " + accepter.identity.NodeID + " up (dialed)",
		"lanes: circuit link with node " + dialer.identity.NodeID + " up (accepted)",
		"lanes: " + pipelineForward + " s0→s3: stream open, the receiving host gave credit",
		"lanes: " + pipelineForward + " s0→s3: first frame received from the sending host",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("the log has no %q:\n%s", line, text)
		}
	}
	if count := strings.Count(text, pipelineForward+" s0→s3: first frame received"); count != 1 {
		t.Errorf("the first frame of %s s0→s3 is logged %d times", pipelineForward, count)
	}
}

func TestSeatWithoutRunCircuitLogsItsWaitingPairs(t *testing.T) {
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := newCircuitWorker(t, ctx, "worker_1")
	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	seed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(seed)
	offer := runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes: map[string]runcontrol.StreamLane{pipelineForward: {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
			Choose: runcontrol.StreamChooser{Kind: "least-loaded"}, FrameMaxBytes: 4096, WindowFrames: 8, ResumeSeconds: 10, Class: "latency",
			Relay: "refused", Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 256, EverySeconds: 30}}},
		Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 1}}
	directory := runcontrol.RunDirectory{Schema: runcontrol.RunDirectorySchema, RunID: pipelineRun, Epoch: 1, Shards: map[string]int64{"stage": 2}}
	for _, seat := range []string{"s0", "s1"} {
		value := int64(seat[1] - '0')
		directory.Seats = append(directory.Seats, runcontrol.DirectorySeat{SeatID: seat, Role: "stage", Shard: &value,
			Range: &[2]int64{value, value + 1}, Groups: map[string]string{}, Holder: "orchestrator"})
	}
	grant := runstream.SignGrant(runstream.PairGrant{RunID: pipelineRun, Epoch: 1, Lane: pipelineForward, FromSeat: "s0", ToSeat: "s1",
		Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", engine)
	workspace := runseat.WorkspaceDirectory(worker.scratch, "att_s0")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := worker.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: pipelineRun, SeatID: "s0", AttemptID: "att_s0", Workspace: workspace,
		Streams: runseat.Streams{SeatOfferStreams: offer, LaneKey: hex.EncodeToString(seed)}}); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_s0",
		"run_id": pipelineRun, "seat_id": "s0", "epoch": 1, "directory": computetest.NewDirectoryServer(t).Put(t, pipelineRun, directory),
		"grants": []any{map[string]any{"type": "pair_grant", "run_id": pipelineRun, "epoch": 1, "lane": pipelineForward, "from_seat": "s0",
			"to_seat": "s1", "carrier": "circuit", "not_after": grant.NotAfter, "engine_key_id": "engine_k", "signature": grant.Signature}}})
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
	if err != nil {
		t.Fatal(err)
	}
	laneKey := base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	peers := map[string]runseat.LanePeer{"s0": {NodeID: worker.identity.NodeID, LaneKey: laneKey}}
	if err := worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: pipelineRun, SeatID: "s0", AttemptID: "att_s0",
		Streams: *value.(*runcontrol.SeatStreams), Peers: peers}); err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	for _, line := range []string{
		"run " + pipelineRun + " lanes: seat s0 applied the directory of epoch 1: 1 pair grants, 0 with this Worker's seats (in-host), 1 with other Workers' seats (circuit); run circuit none",
		"run " + pipelineRun + " lanes: seat s0: its 1 pairs with other Workers' seats wait: its orchestrator named no run circuit",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("the log has no %q:\n%s", line, text)
		}
	}
}

func sortedEqual(left, right []string) bool {
	sort.Strings(left)
	sort.Strings(right)
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
