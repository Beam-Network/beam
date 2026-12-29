//go:build unix

package runs

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/runstream"
	computelanes "github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

const (
	crossRun    = "drun_cross"
	crossEngine = "enginekey_cross"
	crossLane   = "fwd"
)

type crossOrchestrator struct {
	t        *testing.T
	ctx      context.Context
	hotkey   string
	registry *registry.Registry
	run      *RunConnector
	workers  map[string]*gateWorker
	keys     map[string]ed25519.PublicKey
	reporter *gateReporter
	seats    []string
}

func newCrossOrchestrator(t *testing.T, ctx context.Context, hotkey string, workerIDs ...string) *crossOrchestrator {
	t.Helper()
	now := time.Now()
	orchestratorID := "orch_" + hotkey
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: orchestratorID, Hotkey: hotkey, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	o := &crossOrchestrator{t: t, ctx: ctx, hotkey: hotkey, registry: workers, workers: map[string]*gateWorker{}, keys: map[string]ed25519.PublicKey{},
		reporter: &gateReporter{}}
	for _, workerID := range workerIDs {

		root, err := os.MkdirTemp("", "bx")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		public, nodeKey, _ := ed25519.GenerateKey(rand.Reader)
		identity := domain.Identity{WorkerID: workerID, NodeID: circuit.NodeID(public)}
		table, err := circuit.OpenTable(filepath.Join(root, "circuits.json"), identity)
		if err != nil {
			t.Fatal(err)
		}
		service, err := circuit.NewService(identity, nodeKey, table)
		if err != nil {
			t.Fatal(err)
		}

		endpoint := ""
		if !strings.HasPrefix(workerID, "home") {
			if endpoint, err = service.Listen(ctx, "127.0.0.1:0"); err != nil {
				t.Fatal(err)
			}
		} else {
			service.Start(ctx)
		}
		lanes, err := computelanes.NewSeatLanes(filepath.Join(root, "s"), identity.NodeID, func() computelanes.LaneCircuits { return service },
			loopbackDirectories())
		if err != nil {
			t.Fatal(err)
		}
		if err := workers.Join(orchestratordomain.Membership{OrchestratorID: orchestratorID, WorkerID: workerID, NodeID: identity.NodeID,
			Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		capacity := domain.Resources{CPUMillis: 4000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30}
		if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: workerID, NodeID: identity.NodeID, NodePublicKey: public,
			Status: "active", Capabilities: []string{runseat.Capability, runseat.StreamsCapability, runseat.CircuitReverseCapability,
				runseat.CircuitRelayCapability, runseat.CircuitCrossCapability}, CircuitEndpoint: endpoint,
			Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		o.workers[workerID] = &gateWorker{id: workerID, node: identity.NodeID, scratch: filepath.Join(root, "s"), lanes: lanes, circuits: service,
			endpoint: endpoint}
		o.keys[workerID] = public
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: orchestratorID}, workers, crossSignals{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	o.run, err = NewRunConnector(NATSConfig{Hotkey: hotkey}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, workers, gateCircuits{workers: o.workers}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	o.run.SetRoomWorkloadReporter(o.reporter)
	return o
}

type crossSignals struct{}

func (crossSignals) Offer(_ context.Context, _ string, spec domain.Spec) (workloadruntime.Decision, error) {
	return workloadruntime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (crossSignals) Commit(context.Context, string, domain.Commit) error     { return nil }
func (crossSignals) Cancel(context.Context, string, string, string) error    { return nil }
func (crossSignals) Connected(string) bool                                   { return true }
func (crossSignals) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (crossSignals) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }

func crossStreams(engine ed25519.PrivateKey) *runcontrol.SeatOfferStreams {
	return &runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: crossEngine, PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes: map[string]runcontrol.StreamLane{crossLane: {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
			Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 1024, WindowFrames: 2, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 256, EverySeconds: 30}}},
		Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 2}}
}

func (o *crossOrchestrator) hold(seatID, workerID string, streams *runcontrol.SeatOfferStreams) {
	o.run.mu.Lock()
	defer o.run.mu.Unlock()
	o.seats = append(o.seats, seatID)
	start := &runcontrol.SeatStart{HostHeader: runcontrol.HostHeader{RunID: crossRun}, SeatID: seatID, Role: "stage", Lifetime: "session", Epoch: 1, PlanHash: strings.Repeat("e", 64),
		Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: o.hotkey, AttemptID: "att_" + seatID}}
	o.run.seats[runSeatKey(crossRun, seatID)] = &runSeat{runID: crossRun, seatID: seatID, offerID: "offer_" + o.hotkey, groupID: "group_cross",
		role: "stage", lifetime: "session", runtime: "oci", trustLevel: "verified", executionID: "exe_" + seatID, attemptID: "att_" + seatID,
		attempt: 1, workerID: workerID, nodeID: o.workers[workerID].node, start: start, offerExpiresAt: time.Now().Add(time.Minute),
		leaseExpiresAt: time.Now().Add(time.Hour), invocations: map[string]string{}, offerStreams: streams}
}

func (o *crossOrchestrator) crossPeers() []any {
	peers := []any{}
	for _, seatID := range o.seats {
		o.run.mu.Lock()
		workerID := o.run.seats[runSeatKey(crossRun, seatID)].workerID
		o.run.mu.Unlock()
		peer := map[string]any{"seat_id": seatID, "attempt_id": "att_" + seatID, "hotkey": o.hotkey, "worker_id": workerID,
			"node_id": o.workers[workerID].node, "lane_key": o.run.lanePublicKey(crossRun, workerID)}
		if endpoint := o.workers[workerID].endpoint; endpoint != "" {

			peer["endpoint"] = endpoint
		}
		peers = append(peers, peer)
	}
	return peers
}

func withSeat(peer any, seatID, endpoint string) map[string]any {
	copied := map[string]any{}
	for key, value := range peer.(map[string]any) {
		copied[key] = value
	}
	copied["seat_id"], copied["attempt_id"], copied["endpoint"] = seatID, "att_"+seatID, endpoint
	return copied
}

func crossOf(token string, planVersion int, peers []any) map[string]any {
	return map[string]any{"token": token, "plan_version": planVersion, "peers": peers}
}

func (o *crossOrchestrator) offer(epoch int, cross map[string]any) []byte {
	o.t.Helper()
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	seats := make([]any, len(o.seats))
	for rank, seatID := range o.seats {
		seats[rank] = map[string]any{"seat_id": seatID, "attempt_id": "att_" + seatID, "group_id": "group_cross", "rank": rank}
	}
	details := map[string]any{"run_id": crossRun, "hotkey": o.hotkey, "seats": seats, "expires_at": expires,
		"limits":    map[string]any{"max_file_bytes": 1 << 30, "total_bytes_budget": 1 << 36, "inbox_max_bytes": 1 << 32},
		"protocols": []string{runseat.ExchangeProtocol, runseat.StreamProtocol}}
	if cross != nil {
		details["cross"] = cross
	}
	return mustJSON(o.t, map[string]any{"type": "room_workload_offer", "schema_version": "room-workload/v1", "kind": "action.exchange",
		"workload_id": "x-" + crossRun + "-" + o.hotkey, "room_id": "room_cross", "channel_id": crossRun, "source_member_id": o.hotkey,
		"destination_snapshot": map[string]any{"snapshot_version": epoch, "targets": []any{}}, "authorization_epoch": epoch, "plan_epoch": epoch,
		"unit_id": o.hotkey, "epoch": epoch, "attempt": 1, "required_capacity": map[string]any{"capability": "action.exchange", "units": len(seats)},
		"path_authorizations": map[string]any{"source": map[string]any{"path_id": "x-" + crossRun + "-" + o.hotkey, "role": "source",
			"protocol": runseat.ExchangeProtocol, "expires_at": expires, "coordinator_signature": "dhJpKOEe4McTa3aYBYb7WTfDYdD4VxBBEEd1XGWg4U0"},
			"targets": []any{}},
		"offer_expires_at": time.Now().Add(15 * time.Second).UTC().Format(time.RFC3339Nano), "details": details})
}

func (o *crossOrchestrator) answers() []map[string]any {
	o.reporter.mu.Lock()
	defer o.reporter.mu.Unlock()
	var results []map[string]any
	for _, report := range o.reporter.reports {
		if report["message_type"] == "room_workload_provisioning_result" {
			results = append(results, report)
		}
	}
	return results
}

func (o *crossOrchestrator) admit(offer []byte) {
	o.t.Helper()
	before := len(o.answers())
	o.run.HandleExchangeOffer(o.ctx, offer)
	answers := o.answers()
	if len(answers) != before+1 || answers[len(answers)-1]["admitted"] != true {
		o.t.Fatalf("%s's session is not admitted: %v", o.hotkey, answers)
	}
}

func crossToken(t *testing.T) string {
	t.Helper()
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(token)
}

func TestSeatProvisionedCarriesCircuitIdentity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newCrossOrchestrator(t, ctx, "5crossa", "worker_a", "worker_plain")
	now := time.Now()
	observation, _ := a.registry.Observation("worker_plain")
	observation.CircuitEndpoint, observation.ObservedAt = "", now
	if err := a.registry.UpdateObservation(observation, now); err != nil {
		t.Fatal(err)
	}
	a.hold("seat_0", "worker_a", &runcontrol.SeatOfferStreams{})
	a.hold("seat_1", "worker_plain", &runcontrol.SeatOfferStreams{})
	a.run.mu.Lock()
	seats := []*runSeat{a.run.seats[runSeatKey(crossRun, "seat_0")], a.run.seats[runSeatKey(crossRun, "seat_1")]}
	a.run.mu.Unlock()
	for _, lanes := range []bool{true, false} {
		offer := &runcontrol.SeatOffer{RunID: crossRun, OfferID: "offer_5crossa"}
		if lanes {
			offer.Streams = &runcontrol.SeatOfferStreams{}
		}
		message := a.run.seatProvisioned(offer, seats)
		if err := runcontrol.CheckSeatProvisioned(offer, &message); err != nil {
			t.Fatalf("lanes %t: %v", lanes, err)
		}
		data, err := runcontrol.Encode(message)
		if err != nil {
			t.Fatalf("seat_provisioned does not validate: %v", err)
		}
		decoded, err := runcontrol.Decode(runcontrol.BuildSubject("dev", "orch", a.hotkey, "seat_provisioned"), data, runcontrol.DecodeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		provisioned := decoded.(*runcontrol.SeatProvisioned).Seats
		worker := a.workers["worker_a"]
		want := &runcontrol.SeatCircuit{NodeID: worker.node, NodePublicKey: base64.StdEncoding.EncodeToString(a.keys["worker_a"]), Endpoint: worker.endpoint}
		if !reflect.DeepEqual(provisioned[0].Circuit, want) || provisioned[0].WorkerID != "worker_a" {
			t.Fatalf("seat_0's identity %+v, want %+v", provisioned[0].Circuit, want)
		}
		if provisioned[1].Circuit != nil {
			t.Fatalf("a Worker serving no circuit names an identity: %+v", provisioned[1].Circuit)
		}
		wantKey := ""
		if lanes {
			wantKey = base64.StdEncoding.EncodeToString(a.run.laneKey(crossRun, "worker_a").Public().(ed25519.PublicKey))
		}
		if provisioned[0].LaneKey != wantKey {
			t.Fatalf("lanes %t: seat_0's lane key %q, want %q", lanes, provisioned[0].LaneKey, wantKey)
		}
	}
}

func TestCrossOfferRunsOneCircuitOverTwoOrchestrators(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newCrossOrchestrator(t, ctx, "5crossa", "worker_a")
	b := newCrossOrchestrator(t, ctx, "5crossb", "worker_b")
	a.hold("seat_0", "worker_a", &runcontrol.SeatOfferStreams{})
	a.hold("seat_2", "worker_a", &runcontrol.SeatOfferStreams{})
	b.hold("seat_1", "worker_b", &runcontrol.SeatOfferStreams{})
	token := crossToken(t)
	a.admit(a.offer(3, crossOf(token, 3, b.crossPeers())))

	b.admit(b.offer(3, crossOf(token, 3, a.crossPeers())))

	circuitID := runExchangeCircuitID(crossRun)
	planA, planB := a.workers["worker_a"].circuits.Plans(), b.workers["worker_b"].circuits.Plans()
	if len(planA) != 1 || len(planB) != 1 {
		t.Fatalf("plans: %+v / %+v", planA, planB)
	}
	for _, plan := range []circuit.Plan{planA[0], planB[0]} {
		if plan.CircuitID != circuitID || plan.Token != token || plan.PlanVersion != crossPlanVersion(3) || len(plan.Peers) != 2 ||
			plan.Peers[0].WorkerID != "worker_a" || plan.Peers[0].NodeID != a.workers["worker_a"].node || plan.Peers[0].Endpoint != a.workers["worker_a"].endpoint ||
			plan.Peers[1].WorkerID != "worker_b" || plan.Peers[1].NodeID != b.workers["worker_b"].node || plan.Peers[1].Endpoint != b.workers["worker_b"].endpoint {
			t.Fatalf("the run circuit: %+v", plan)
		}
	}
	if !reflect.DeepEqual(planA[0].Peers, planB[0].Peers) {
		t.Fatalf("the orchestrators issued different circuits: %+v / %+v", planA[0].Peers, planB[0].Peers)
	}

	dialer, acceptor := a.workers["worker_a"], b.workers["worker_b"]
	if acceptor.node < dialer.node {
		dialer, acceptor = acceptor, dialer
	}
	accepted := make(chan *circuit.Conn, 1)
	go func() {
		conn, err := acceptor.circuits.AcceptFor(ctx, runseat.StreamProtocol, circuitID)
		if err != nil {
			t.Error(err)
			close(accepted)
			return
		}
		accepted <- conn
	}()
	dialed, err := dialer.circuits.Dial(ctx, circuitID, acceptor.node, circuit.OpenRequest{Protocol: runseat.StreamProtocol,
		Metadata: map[string]string{"run_id": crossRun}})
	if err != nil {
		t.Fatalf("%s cannot open a stream to %s over the run circuit: %v", dialer.id, acceptor.id, err)
	}
	defer dialed.Close()
	var conn *circuit.Conn
	select {
	case conn = <-accepted:
	case <-time.After(10 * time.Second):
		t.Fatal("no stream accepted")
	}
	if conn == nil {
		t.FailNow()
	}
	defer conn.Close()
	if conn.Peer.NodeID != dialer.node || conn.Metadata["run_id"] != crossRun {
		t.Fatalf("accepted from %s, metadata %v", conn.Peer.NodeID, conn.Metadata)
	}
	for _, direction := range []struct {
		from, to io.ReadWriter
		frame    []byte
	}{{dialed, conn, []byte("frame from " + dialer.id)}, {conn, dialed, []byte("frame from " + acceptor.id)}} {
		if _, err := direction.from.Write(direction.frame); err != nil {
			t.Fatal(err)
		}
		received := make([]byte, len(direction.frame))
		if _, err := io.ReadFull(direction.to, received); err != nil || !bytes.Equal(received, direction.frame) {
			t.Fatalf("received %q: %v", received, err)
		}
	}

	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	a.hold("seat_4", "worker_a", &runcontrol.SeatOfferStreams{})
	var grants []runstream.PairGrant
	for _, pair := range [][2]string{{"seat_0", "seat_1"}, {"seat_2", "seat_0"}} {
		grants = append(grants, runstream.SignGrant(runstream.PairGrant{RunID: crossRun, Epoch: 1, Lane: crossLane, FromSeat: pair[0], ToSeat: pair[1],
			Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, crossEngine, engine))
	}
	message := crossSeatStreams(t, "seat_0", []string{"seat_0", "seat_1", "seat_2", "seat_4"}, grants)
	a.run.mu.Lock()
	forwarded := a.run.laneStreamsLocked(message)
	keys := a.run.laneKeys[crossRun]
	a.run.mu.Unlock()
	wantB := runseat.LanePeer{NodeID: b.workers["worker_b"].node, LaneKey: b.run.lanePublicKey(crossRun, "worker_b")}
	wantA := runseat.LanePeer{NodeID: a.workers["worker_a"].node, LaneKey: a.run.lanePublicKey(crossRun, "worker_a")}
	if forwarded.Circuit != circuitID || len(forwarded.LanePeers) != 3 || forwarded.LanePeers["seat_0"] != wantA || forwarded.LanePeers["seat_1"] != wantB ||
		forwarded.LanePeers["seat_2"] != wantA {
		t.Fatalf("seat_streams of seat_0: circuit %q, peers %+v", forwarded.Circuit, forwarded.LanePeers)
	}
	if len(keys) != 3 || keys["seat_1"] == nil || keys["seat_4"] != nil {
		t.Fatalf("the lane keys recorded to check receipts: %v", keys)
	}

	a.admit(a.offer(3, crossOf(token, 4, b.crossPeers())))
	if plans := a.workers["worker_a"].circuits.Plans(); len(plans) != 1 || plans[0].PlanVersion != crossPlanVersion(4) || plans[0].Token != token ||
		!reflect.DeepEqual(plans[0].Peers, planA[0].Peers) {
		t.Fatalf("worker_a's circuit at the next version: %+v", plans)
	}

	before := len(b.answers())
	b.run.HandleExchangeOffer(ctx, b.offer(4, crossOf(crossToken(t), 2, a.crossPeers())))
	if answers := b.answers(); len(answers) != before {
		t.Fatalf("a re-offer of an older plan version is answered: %v", answers[len(answers)-1])
	}
	if plans := b.workers["worker_b"].circuits.Plans(); len(plans) != 1 || plans[0].Token != token {
		t.Fatalf("worker_b's circuit after an older plan version: %+v", plans)
	}
	next := crossToken(t)
	a.admit(a.offer(5, crossOf(next, 5, b.crossPeers())))
	if plans := a.workers["worker_a"].circuits.Plans(); len(plans) != 1 || plans[0].Token != next || plans[0].PlanVersion != crossPlanVersion(5) {
		t.Fatalf("worker_a's circuit after the next version: %+v", plans)
	}

	a.hold("seat_3", "worker_a", &runcontrol.SeatOfferStreams{})
	a.admit(a.offer(5, nil))
	if plans := a.workers["worker_a"].circuits.Plans(); len(plans) != 0 {
		t.Fatalf("one Worker here holds the circuit alone: %+v", plans)
	}
}

func crossSeatStreams(t *testing.T, seatID string, seats []string, grants []runstream.PairGrant) *runcontrol.SeatStreams {
	t.Helper()
	directory := []any{}
	for shard, seat := range seats {
		directory = append(directory, map[string]any{"seat_id": seat, "role": "stage", "shard": shard, "range": []int{shard, shard + 1},
			"groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"})
	}
	listed := []any{}
	for _, grant := range grants {
		listed = append(listed, map[string]any{"type": "pair_grant", "run_id": grant.RunID, "epoch": grant.Epoch, "lane": grant.Lane,
			"from_seat": grant.FromSeat, "to_seat": grant.ToSeat, "carrier": grant.Carrier, "not_after": grant.NotAfter,
			"engine_key_id": grant.EngineKeyID, "signature": grant.Signature})
	}
	ref, _ := seatDirectory(t, crossRun, map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": crossRun, "epoch": 1,
		"shards": map[string]any{"stage": len(seats)}, "seats": directory})
	encoded := mustJSON(t, map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_" + seatID,
		"run_id": crossRun, "seat_id": seatID, "epoch": 1, "grants": listed, "directory": ref})
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
	if err != nil {
		t.Fatal(err)
	}
	return value.(*runcontrol.SeatStreams)
}

type laneProgram struct {
	t       *testing.T
	conn    net.Conn
	records chan laneRecord
}

type laneRecord struct {
	header  map[string]any
	payload []byte
}

func connectLaneProgram(t *testing.T, workspace string) *laneProgram {
	t.Helper()

	short := os.TempDir()
	if len(short) > 40 {
		short = "/tmp"
	}
	link, err := os.MkdirTemp(short, "bs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(link) })
	if err := os.Symlink(runseat.LaneSocketPath(workspace), filepath.Join(link, "s")); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", filepath.Join(link, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	program := &laneProgram{t: t, conn: conn, records: make(chan laneRecord, 64)}
	go func() {
		defer close(program.records)
		for {
			header, payload, err := runstream.ReadSocketRecord(conn, -1)
			if err != nil {
				return
			}
			var decoded map[string]any
			if json.Unmarshal(header, &decoded) == nil {
				program.records <- laneRecord{header: decoded, payload: payload}
			}
		}
	}()
	return program
}

func (p *laneProgram) write(header any, payload []byte) {
	p.t.Helper()
	record, err := runstream.EncodeSocketRecord(header, payload)
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.conn.Write(record); err != nil {
		p.t.Fatal(err)
	}
}

func (p *laneProgram) next(types ...string) laneRecord {
	p.t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case record, open := <-p.records:
			if !open {
				p.t.Fatal("the seat socket closed")
			}
			for _, kind := range types {
				if record.header["type"] == kind {
					return record
				}
			}
		case <-timeout:
			p.t.Fatalf("no %v from the lane host", types)
		}
	}
}

func (p *laneProgram) send(payload []byte) {
	p.t.Helper()
	p.sendOn(crossLane, payload)
}

func (p *laneProgram) sendOn(lane string, payload []byte) {
	p.t.Helper()
	for {
		p.write(runstream.SocketSend{Type: runstream.SocketSendType, Lane: lane, Key: "0"}, payload)
		if answer := p.next(runstream.SocketSentType, runstream.SocketBlockedType); answer.header["type"] == runstream.SocketSentType {
			return
		}
		p.next(runstream.SocketReadyType)
	}
}

func crossLanePair(t *testing.T, ctx context.Context, frames int) (a, b *crossOrchestrator) {
	t.Helper()
	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	streams := crossStreams(engine)
	a = newCrossOrchestrator(t, ctx, "5crossa", "worker_a")
	b = newCrossOrchestrator(t, ctx, "5crossb", "worker_b")
	a.hold("seat_0", "worker_a", streams)
	b.hold("seat_1", "worker_b", streams)
	token := crossToken(t)
	a.admit(a.offer(1, crossOf(token, 1, b.crossPeers())))
	b.admit(b.offer(1, crossOf(token, 1, a.crossPeers())))

	grant := runstream.SignGrant(runstream.PairGrant{RunID: crossRun, Epoch: 1, Lane: crossLane, FromSeat: "seat_0", ToSeat: "seat_1",
		Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, crossEngine, engine)
	programs := map[string]*laneProgram{}
	for _, side := range []struct {
		o            *crossOrchestrator
		seat, worker string
	}{{a, "seat_0", "worker_a"}, {b, "seat_1", "worker_b"}} {
		worker := side.o.workers[side.worker]
		attempt := "att_" + side.seat
		workspace := runseat.WorkspaceDirectory(worker.scratch, attempt)
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		side.o.run.mu.Lock()
		seat := *side.o.run.seats[runSeatKey(crossRun, side.seat)]
		side.o.run.mu.Unlock()
		laneStreams, code, detail := side.o.run.seatStreams(&runcontrol.SeatStart{HostHeader: runcontrol.HostHeader{RunID: crossRun}, EngineKeyID: crossEngine}, seat)
		if code != "" {
			t.Fatalf("%s: %s: %s", side.seat, code, detail)
		}
		if err := worker.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: crossRun, SeatID: side.seat, AttemptID: attempt, Workspace: workspace,
			Streams: *laneStreams}); err != nil {
			t.Fatal(err)
		}
		message := crossSeatStreams(t, side.seat, []string{"seat_0", "seat_1"}, []runstream.PairGrant{grant})
		side.o.run.mu.Lock()
		forwarded := side.o.run.laneStreamsLocked(message)
		side.o.run.mu.Unlock()
		if forwarded.Circuit == "" || forwarded.LanePeers["seat_0"].LaneKey == "" || forwarded.LanePeers["seat_1"].LaneKey == "" {
			t.Fatalf("%s's seat_streams: %+v", side.seat, forwarded)
		}
		if err := worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: crossRun, SeatID: side.seat, AttemptID: attempt, Streams: *forwarded.SeatStreams,
			Peers: forwarded.LanePeers, Circuit: forwarded.Circuit}); err != nil {
			t.Fatalf("%s: %v", side.seat, err)
		}
		programs[side.seat] = connectLaneProgram(t, workspace)
	}

	programs["seat_1"].write(runstream.SocketRead{Type: runstream.SocketReadType, Frames: frames}, nil)
	for index := range frames {
		programs["seat_0"].send([]byte(fmt.Sprintf("frame %d from a's Worker", index)))
	}
	for index := range frames {
		frame := programs["seat_1"].next(runstream.SocketFrameType)
		if frame.header["from"] != "seat_0" || string(frame.payload) != fmt.Sprintf("frame %d from a's Worker", index) {
			t.Fatalf("seat_1 received %v %q", frame.header, frame.payload)
		}
	}
	return a, b
}

func TestCrossLaneReceiptRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const frames = 4
	a, b := crossLanePair(t, ctx, frames)

	sent, err := a.workers["worker_a"].lanes.LaneState(ctx, runseat.LaneSeat{RunID: crossRun, SeatID: "seat_0", AttemptID: "att_seat_0", Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	received, err := b.workers["worker_b"].lanes.LaneState(ctx, runseat.LaneSeat{RunID: crossRun, SeatID: "seat_1", AttemptID: "att_seat_1", Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent.Receipts) == 0 || len(sent.Receipts) != len(received.Receipts) {
		t.Fatalf("receipts: sent %+v, received %+v", sent.Receipts, received.Receipts)
	}
	keyA := a.run.laneKey(crossRun, "worker_a").Public().(ed25519.PublicKey)
	keyB := b.run.laneKey(crossRun, "worker_b").Public().(ed25519.PublicKey)
	receipts, counted := []runstream.Receipt{}, uint64(0)
	for index, booked := range sent.Receipts {
		receipt, other := booked.Receipt, received.Receipts[index]
		if !booked.Out || other.Out || receipt.SigReceiver == nil || other.Receipt.SigReceiver == nil || *receipt.SigReceiver != *other.Receipt.SigReceiver {
			t.Fatalf("the two sides booked different receipts: %+v / %+v", booked, other)
		}
		receipt.SigReceiver = nil
		other.Receipt.SigReceiver = nil
		if receipt != other.Receipt {
			t.Fatalf("the two sides booked different receipts: %+v / %+v", booked, other)
		}
		if sender, receiver := runstream.VerifyReceipt(crossRun, booked.Receipt, keyA, keyB); !sender || !receiver {
			t.Fatalf("the receipt %+v is not signed with both Workers' lane keys", booked.Receipt)
		}
		receipts, counted = append(receipts, booked.Receipt), counted+booked.Receipt.Frames
	}
	if counted != frames {
		t.Fatalf("the receipts count %d frames, not %d", counted, frames)
	}

	a.run.mu.Lock()
	seat0 := *a.run.seats[runSeatKey(crossRun, "seat_0")]
	a.run.mu.Unlock()
	b.run.mu.Lock()
	seat1 := *b.run.seats[runSeatKey(crossRun, "seat_1")]
	b.run.mu.Unlock()
	a.run.takeStreamReceipts(seat0, &runseat.StreamReceiptsEvent{Round: 1, Receipts: append(sent.Receipts, received.Receipts...)})
	b.run.takeStreamReceipts(seat1, &runseat.StreamReceiptsEvent{Round: 1, Receipts: received.Receipts})
	runstream.SortReceipts(receipts)
	root, err := runstream.ReceiptBatchRoot(receipts)
	if err != nil {
		t.Fatal(err)
	}
	for _, side := range []struct {
		o          *crossOrchestrator
		seat, peer string
		dir        string
	}{{a, "seat_0", "seat_1", runcontrol.StreamDirOut}, {b, "seat_1", "seat_0", runcontrol.StreamDirIn}} {
		entry := crossReceiptsEntry(t, side.o)
		var payload runcontrol.StreamReceipts
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if entry.Author.SeatID != side.seat || payload.SeatID != side.seat || len(payload.Lanes) != 1 || payload.Batch.MerkleRoot != root {
			t.Fatalf("%s's stream.receipts: author %+v, %+v", side.o.hotkey, entry.Author, payload)
		}
		row := payload.Lanes[0]
		if row.SeatID != side.seat || row.Peer != side.peer || row.Dir != side.dir || row.Frames != frames || row.Lane != crossLane || row.Lost != 0 {
			t.Fatalf("%s's row %+v", side.o.hotkey, row)
		}
	}
}

func TestCrossLaneReceiptsByPeriod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const frames = 256
	before := runstream.ReceiptPeriod(time.Now())
	a, b := crossLanePair(t, ctx, frames)
	take := func(o *crossOrchestrator, worker, seat string, through uint64) []runseat.BookedReceipt {
		state, err := o.workers[worker].lanes.LaneState(ctx, runseat.LaneSeat{RunID: crossRun, SeatID: seat, AttemptID: "att_" + seat, ThroughPeriod: through})
		if err != nil {
			t.Fatal(err)
		}
		return state.Receipts
	}

	if sent, received := take(a, "worker_a", "seat_0", before-runstream.PeriodSeconds), take(b, "worker_b", "seat_1", before-runstream.PeriodSeconds); len(sent)+len(received) > 0 {
		t.Fatalf("an earlier period took %+v and %+v", sent, received)
	}
	var sent, received []runseat.BookedReceipt
	deadline := time.Now().Add(10 * time.Second)
	for len(sent) == 0 || len(received) == 0 {
		through := runstream.ReceiptPeriod(time.Now()) + runstream.PeriodSeconds
		sent = append(sent, take(a, "worker_a", "seat_0", through)...)
		received = append(received, take(b, "worker_b", "seat_1", through)...)
		if time.Now().After(deadline) {
			t.Fatalf("booked: sent %+v, received %+v", sent, received)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(sent) != 1 || len(received) != 1 || !sent[0].Out || received[0].Out || sent[0].Receipt.Period != received[0].Receipt.Period ||
		sent[0].Receipt.Period < before || sent[0].Receipt.Frames != frames {
		t.Fatalf("the two sides booked %+v and %+v", sent, received)
	}
	period := sent[0].Receipt.Period
	a.run.mu.Lock()
	seat0 := *a.run.seats[runSeatKey(crossRun, "seat_0")]
	a.run.mu.Unlock()
	b.run.mu.Lock()
	seat1 := *b.run.seats[runSeatKey(crossRun, "seat_1")]
	b.run.mu.Unlock()

	a.run.takeStreamReceipts(seat0, &runseat.StreamReceiptsEvent{Period: period + runstream.PeriodSeconds, Receipts: sent})
	a.run.takeStreamReceipts(seat0, &runseat.StreamReceiptsEvent{Period: period, Receipts: sent})
	b.run.takeStreamReceipts(seat1, &runseat.StreamReceiptsEvent{Period: period, Receipts: received})
	heads := map[string]string{}
	for _, side := range []struct {
		o          *crossOrchestrator
		seat, peer string
		dir        string
	}{{a, "seat_0", "seat_1", runcontrol.StreamDirOut}, {b, "seat_1", "seat_0", runcontrol.StreamDirIn}} {
		entry := crossReceiptsEntry(t, side.o)
		var payload runcontrol.StreamReceipts
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Round != nil || payload.Period == nil || *payload.Period != (runcontrol.ReceiptsPeriod{StartedAt: runstream.PeriodOf(period).StartedAt, Seconds: runstream.PeriodSeconds}) {
			t.Fatalf("%s's stream.receipts covers %+v / %+v", side.o.hotkey, payload.Round, payload.Period)
		}
		row := payload.Lanes[0]
		if len(payload.Lanes) != 1 || row.SeatID != side.seat || row.Peer != side.peer || row.Dir != side.dir || row.Frames != frames {
			t.Fatalf("%s's rows %+v", side.o.hotkey, payload.Lanes)
		}
		heads[row.Dir] = row.ChainHead
	}
	if heads[runcontrol.StreamDirOut] != heads[runcontrol.StreamDirIn] {
		t.Fatalf("the two ends' rows end on different chain heads: %v", heads)
	}
}

func crossReceiptsEntry(t *testing.T, o *crossOrchestrator) *runcontrol.Entry {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		o.run.flushStreamReceipts(o.ctx)
		var found []*runcontrol.Entry
		o.run.mu.Lock()
		for _, queued := range o.run.outbox[crossRun] {
			body, err := base64.StdEncoding.DecodeString(queued.item.BodyBase64)
			if err != nil {
				o.run.mu.Unlock()
				t.Fatal(err)
			}
			entry, err := runcontrol.DecodeEntry(body)
			if err != nil {
				o.run.mu.Unlock()
				t.Fatalf("a signed entry does not validate: %v", err)
			}
			if entry.Kind == runcontrol.EntryStreamReceipts {
				found = append(found, entry)
			}
		}
		o.run.mu.Unlock()
		if len(found) > 1 {
			t.Fatalf("%s authored %d stream.receipts entries", o.hotkey, len(found))
		}
		if len(found) == 1 {
			return found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s authored no stream.receipts", o.hotkey)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestCrossOfferChecks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newCrossOrchestrator(t, ctx, "5crossa", "worker_a")
	b := newCrossOrchestrator(t, ctx, "5crossb", "worker_b")
	a.hold("seat_0", "worker_a", &runcontrol.SeatOfferStreams{})
	b.hold("seat_1", "worker_b", &runcontrol.SeatOfferStreams{})
	b.hold("seat_2", "worker_b", &runcontrol.SeatOfferStreams{})
	peers := func(change func(peer map[string]any)) []any {
		listed := b.crossPeers()
		change(listed[0].(map[string]any))
		return listed
	}

	many := func(count int) []any {
		listed := []any{}
		for index := range count {
			peer := maps.Clone(b.crossPeers()[0].(map[string]any))
			peer["seat_id"], peer["attempt_id"] = fmt.Sprintf("seat_x%d", index), fmt.Sprintf("att_x%d", index)
			listed = append(listed, peer)
		}
		return listed
	}
	for name, cross := range map[string]map[string]any{
		"no cross":           nil,
		"a short token":      crossOf(base64.RawURLEncoding.EncodeToString(make([]byte, 16)), 1, b.crossPeers()),
		"plan version 0":     crossOf(crossToken(t), 0, b.crossPeers()),
		"no peers":           crossOf(crossToken(t), 1, []any{}),
		"a peer of its own":  crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["hotkey"] = "5CROSSA" })),
		"a session seat":     crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["seat_id"] = "seat_0" })),
		"a malformed node":   crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["node_id"] = "node_x" })),
		"no port":            crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["endpoint"] = "198.51.100.9" })),
		"no lane key":        crossOf(crossToken(t), 1, peers(func(peer map[string]any) { delete(peer, "lane_key") })),
		"a malformed key":    crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["lane_key"] = "not-a-key" })),
		"two identities":     crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["endpoint"] = "198.51.100.9:7443" })),
		"two lane keys":      crossOf(crossToken(t), 1, peers(func(peer map[string]any) { peer["lane_key"] = a.run.lanePublicKey(crossRun, "worker_a") })),
		"a seat named twice": crossOf(crossToken(t), 1, append(b.crossPeers(), b.crossPeers()[0])),
		"two endpoints":      crossOf(crossToken(t), 1, append(b.crossPeers(), withSeat(b.crossPeers()[0], "seat_9", "198.51.100.9:7443"))),
		"513 peers":          crossOf(crossToken(t), 1, many(513)),
	} {
		t.Run(name, func(t *testing.T) {
			var offer exchangeSessionOffer
			if err := json.Unmarshal(a.offer(1, cross), &offer); err != nil {
				t.Fatal(err)
			}
			if err := checkExchangeOffer(offer, time.Now()); err == nil {
				t.Fatal("the offer is accepted")
			}
		})
	}
	for _, listed := range [][]any{b.crossPeers(), many(512)} {
		var offer exchangeSessionOffer
		if err := json.Unmarshal(a.offer(1, crossOf(crossToken(t), 1, listed)), &offer); err != nil {
			t.Fatal(err)
		}
		if err := checkExchangeOffer(offer, time.Now()); err != nil {
			t.Fatalf("a valid cross offer of %d peers: %v", len(listed), err)
		}
	}

	mixed := append(b.crossPeers(), withSeat(b.crossPeers()[0], "seat_9", ""))
	delete(mixed[len(mixed)-1].(map[string]any), "endpoint")
	var mixedOffer exchangeSessionOffer
	if err := json.Unmarshal(a.offer(1, crossOf(crossToken(t), 1, mixed)), &mixedOffer); err != nil {
		t.Fatal(err)
	}
	if err := checkExchangeOffer(mixedOffer, time.Now()); err != nil {
		t.Fatalf("a Worker named with and without its endpoint: %v", err)
	}

	a.run.HandleExchangeOffer(ctx, a.offer(1, crossOf(crossToken(t), 1, peers(func(peer map[string]any) { delete(peer, "lane_key") }))))
	if answers := a.answers(); len(answers) != 0 || len(a.workers["worker_a"].circuits.Plans()) != 0 {
		t.Fatalf("a cross peer without a lane key: %v", answers)
	}

	now := time.Now()
	observation, _ := a.registry.Observation("worker_a")
	capabilities := observation.Capabilities
	observation.CircuitEndpoint, observation.ObservedAt = "", now
	observation.Capabilities = slices.DeleteFunc(slices.Clone(capabilities), func(capability string) bool { return capability == runseat.CircuitCrossCapability })
	if err := a.registry.UpdateObservation(observation, now); err != nil {
		t.Fatal(err)
	}
	a.run.HandleExchangeOffer(ctx, a.offer(1, crossOf(crossToken(t), 1, b.crossPeers())))
	answers := a.answers()
	if len(answers) != 1 || answers[0]["admitted"] == true || !strings.HasPrefix(answers[0]["reason"].(string), "circuit_unavailable") {
		t.Fatalf("a session without a Worker serving circuits: %v", answers)
	}

	observation.Capabilities, observation.ObservedAt = capabilities, time.Now()
	if err := a.registry.UpdateObservation(observation, time.Now()); err != nil {
		t.Fatal(err)
	}
	a.run.HandleExchangeOffer(ctx, a.offer(2, crossOf(crossToken(t), 2, b.crossPeers())))
	if answers := a.answers(); len(answers) != 2 || answers[1]["admitted"] != true {
		t.Fatalf("a session of a home Worker listing circuit.cross: %v", answers)
	}
	if plans := a.workers["worker_a"].circuits.Plans(); len(plans) != 1 {
		t.Fatalf("worker_a's plans: %+v", plans)
	} else if peer, ok := plans[0].Peer(a.workers["worker_a"].node); !ok || !peer.DialOnly() {
		t.Fatalf("worker_a in its plan: %+v", plans[0].Peers)
	}
}

func TestExchangePlanVersionsOrder(t *testing.T) {
	now := time.Now()
	exchange := &runExchange{}
	alone := exchange.nextVersion(now)
	exchange.version = alone
	again := exchange.nextVersion(now)
	exchange.version = crossPlanVersion(3)
	after := exchange.nextVersion(now)
	exchange.version = after
	later := exchange.nextVersion(now)
	if !(alone < again && again < crossPlanVersion(1) && crossPlanVersion(3) < after && after < later && later < crossPlanVersion(4)) {
		t.Fatalf("versions %d, %d, %d, %d, %d, %d", alone, again, crossPlanVersion(1), after, later, crossPlanVersion(4))
	}
}
