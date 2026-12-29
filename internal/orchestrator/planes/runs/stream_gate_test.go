//go:build unix

package runs

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/runstream"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	computelanes "github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	computeseat "github.com/Beam-Network/beam/internal/worker/planes/compute/seat"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const (
	gateRun     = "drun_gate1w"
	gateHotkey  = "5gatehotkeyorchestrator"
	gateEngine  = "enginekey_gate"
	gateLane    = "fwd"
	gateStep    = "train"
	gateSlot    = "stage"
	gateSeed    = "gate-one"
	gateFrames  = 8
	gateBytes   = 4096
	gateWindow  = 2
	gateShards  = 3
	gateRounds  = 2
	gateImage   = "docker.io/library/python:3.12-slim@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	gatePlanSum = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

func gateSeat(shard int) string { return "seat_stage_" + strconv.Itoa(shard) }

type gateWorker struct {
	id, node string
	scratch  string
	seats    *computeseat.SeatHandler
	signals  *computeseat.SignalHandler
	lanes    *computelanes.SeatLanes
	circuits *circuit.Service
	endpoint string
}

type gateControl struct {
	t       *testing.T
	ctx     context.Context
	run     *RunConnector
	workers map[string]*gateWorker

	mu      sync.Mutex
	offered map[string]domain.Spec
	cancels map[string]context.CancelFunc
	stopped bool
	wait    sync.WaitGroup
}

func (c *gateControl) Connected(string) bool { return true }

func (c *gateControl) Offer(_ context.Context, workerID string, spec domain.Spec) (runtime.Decision, error) {
	worker := c.workers[workerID]
	decision := runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID}
	var err error
	switch {
	case worker == nil:
		err = fmt.Errorf("no Worker %s", workerID)
	case spec.Kind == domain.KindRunSeat:
		err = worker.seats.Validate(spec)
	case spec.Kind == domain.KindRunSignal:
		err = worker.signals.Validate(spec)
	default:
		err = fmt.Errorf("kind %s", spec.Kind)
	}
	if err != nil {
		decision.Reason = err.Error()
		return decision, nil
	}
	c.mu.Lock()
	c.offered[spec.Key()] = spec
	c.mu.Unlock()
	decision.Accepted = true
	return decision, nil
}

func (c *gateControl) Commit(_ context.Context, workerID string, commit domain.Commit) error {
	c.mu.Lock()
	spec, found := c.offered[commit.Key()]
	if !found || c.stopped {
		c.mu.Unlock()
		return fmt.Errorf("no offer %s", commit.Key())
	}
	ctx, cancel := context.WithCancel(c.ctx)
	c.cancels[commit.Key()] = cancel
	c.wait.Add(1)
	c.mu.Unlock()
	worker := c.workers[workerID]
	record := dispatch.Record{Source: dispatch.SourceRun, WorkloadKey: spec.Key(), WorkerID: workerID, Spec: spec}
	go func() {
		defer c.wait.Done()
		defer cancel()
		var result domain.Result
		var err error
		if spec.Kind == domain.KindRunSignal {
			result, err = worker.signals.Execute(ctx, spec)
		} else {

			reports := make(chan map[string]string, 1024)
			delivered := make(chan struct{})
			go func() {
				defer close(delivered)
				for outputs := range reports {
					_ = c.run.DeliverProgress(c.ctx, record, domain.Progress{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID,
						State: domain.StateRunning, Outputs: outputs, ObservedAt: time.Now()})
				}
			}()
			reporter := workloadprogress.WithReporter(ctx, func(outputs map[string]string) { reports <- outputs })
			result, err = worker.seats.Execute(reporter, spec)
			close(reports)
			<-delivered
		}
		result.WorkloadID, result.AttemptID = spec.WorkloadID, spec.AttemptID
		result.State = domain.StateCompleted
		if err != nil {
			result.State, result.ErrorMessage = domain.StateFailed, err.Error()
		}
		_ = c.run.DeliverResult(c.ctx, record, result)
	}()
	return nil
}

func (c *gateControl) Cancel(_ context.Context, _, workloadID, attemptID string) error {
	c.mu.Lock()
	cancel := c.cancels[workloadID+"/"+attemptID]
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (c *gateControl) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (c *gateControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }

type gateCircuits struct{ workers map[string]*gateWorker }

func (c gateCircuits) UpsertCircuit(_ context.Context, plan circuit.Plan) error {
	for _, peer := range plan.Peers {
		if worker := c.workers[peer.WorkerID]; worker != nil {
			if err := worker.circuits.Upsert(plan); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c gateCircuits) UpsertCrossCircuit(ctx context.Context, plan circuit.Plan, foreign []string) error {
	for _, workerID := range foreign {
		if c.workers[workerID] != nil {
			return fmt.Errorf("worker %s is not foreign", workerID)
		}
	}

	for _, peer := range plan.Peers {
		worker := c.workers[peer.WorkerID]
		if worker == nil {
			continue
		}
		for _, current := range worker.circuits.Plans() {
			if current.CircuitID == plan.CircuitID && current.PlanVersion == plan.PlanVersion && current.Token == plan.Token &&
				reflect.DeepEqual(current.Peers, plan.Peers) {
				relays := plan.Relays
				plan = current
				plan.Relays = relays
			}
		}
		break
	}
	return c.UpsertCircuit(ctx, plan)
}

func (c gateCircuits) RevokeCircuit(_ context.Context, revocation circuit.Revocation) error {
	for _, worker := range c.workers {
		_ = worker.circuits.Revoke(revocation)
	}
	return nil
}

type gateReporter struct {
	mu      sync.Mutex
	reports []map[string]any
}

func (r *gateReporter) ReportRoomWorkload(_ context.Context, messageType string, payload any) error {
	data, _ := json.Marshal(payload)
	var report map[string]any
	_ = json.Unmarshal(data, &report)
	report["message_type"] = messageType
	r.mu.Lock()
	r.reports = append(r.reports, report)
	r.mu.Unlock()
	return nil
}

type streamGate struct {
	t         *testing.T
	ctx       context.Context
	run       *RunConnector
	control   *gateControl
	engineKey ed25519.PrivateKey
	code      []byte
	codeSHA   string

	directory map[string]any
	placement map[string]string
	attempts  map[string]string
	reporter  *gateReporter

	closeAtOpen bool

	retain *runcontrol.StreamRetain
}

func newStreamGate(t *testing.T, workers []string) *streamGate {
	t.Helper()
	return newStreamGateRunning(t, workers, gateCode)
}

func newStreamGateRunning(t *testing.T, workers []string, code func(*testing.T) []byte) *streamGate {
	t.Helper()
	return newStreamGateWith(t, workers, code, nil)
}

func newStreamGateWith(t *testing.T, workers []string, code func(*testing.T) []byte, dialOnly map[string]bool) *streamGate {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 runs the stage programs")
	}
	if output, err := exec.Command(python, "-c", "import sys; assert sys.version_info >= (3, 12)").CombinedOutput(); err != nil {
		t.Skipf("the stage programs need Python 3.12: %s", output)
	}
	ctx, cancel := context.WithCancel(context.Background())
	gate := &streamGate{t: t, ctx: ctx, placement: map[string]string{}, attempts: map[string]string{}}
	_, gate.engineKey, _ = ed25519.GenerateKey(rand.Reader)
	gate.code = code(t)
	gate.directory, _ = seatDirectory(t, gateRun, directoryOf())
	sum := sha256.Sum256(gate.code)
	gate.codeSHA = hex.EncodeToString(sum[:])
	now := time.Now()
	orchestrators, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch_gate", Hotkey: gateHotkey, CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	control := &gateControl{t: t, ctx: ctx, workers: map[string]*gateWorker{}, offered: map[string]domain.Spec{}, cancels: map[string]context.CancelFunc{}}
	engine := gateEngineScript(t)
	capabilities := []string{runseat.Capability}
	if len(dialOnly) > 0 {
		capabilities = append(capabilities, runseat.CircuitReverseCapability)
	}
	for _, workerID := range workers {
		worker := newGateWorker(t, ctx, workerID, engine, gate.code, gate.codeSHA, !dialOnly[workerID])
		control.workers[workerID] = worker
		if err := orchestrators.Join(orchestratordomain.Membership{OrchestratorID: "orch_gate", WorkerID: workerID, NodeID: worker.node,
			Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		if err := orchestrators.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: workerID, NodeID: worker.node, Status: "active",
			Capabilities: capabilities, ObservedAt: now, CircuitEndpoint: worker.endpoint,
			Total:     domain.Resources{CPUMillis: 16000, MemoryBytes: 64 << 30, ScratchBytes: 64 << 30},
			Available: domain.Resources{CPUMillis: 16000, MemoryBytes: 64 << 30, ScratchBytes: 64 << 30}}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch_gate"}, orchestrators, control, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: gateHotkey}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, orchestrators, gateCircuits{workers: control.workers}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	tasks.RegisterSink(dispatch.SourceRun, run)
	gate.reporter = &gateReporter{}
	run.SetRoomWorkloadReporter(gate.reporter)
	control.run = run
	gate.run, gate.control = run, control
	t.Cleanup(func() {
		control.mu.Lock()
		control.stopped = true
		control.mu.Unlock()
		cancel()
		done := make(chan struct{})
		go func() { control.wait.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the seat hosts did not stop")
		}
	})
	return gate
}

func (g *streamGate) seatOffer() *runcontrol.SeatOffer {
	g.t.Helper()
	seats := make([]runcontrol.OfferSeat, gateShards)
	for shard := range gateShards {
		seats[shard] = runcontrol.OfferSeat{SeatID: gateSeat(shard), ExecutionID: "exe_" + gateSeat(shard), AttemptID: "att_" + strconv.Itoa(shard),
			Attempt: 1, Rank: int64(shard)}
	}
	offer := runcontrol.SeatOffer{Header: runcontrol.Header{Type: "seat_offer", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "msg_offer_gate"},
		RunID: gateRun, OfferID: "offer_gate", GroupID: "group_gate", Role: "stage", Lifetime: "session", Runtime: "oci", TrustLevel: "verified",
		Resources:      runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 268435456, ScratchBytes: 67108864},
		Slots:          []runcontrol.OfferSlot{{Slot: gateSlot, Package: "@beam/py-synthetic-stage", Version: "1.0.0", ArtifactSHA256: g.codeSHA}},
		OfferExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339), Seats: seats,
		Streams: &runcontrol.SeatOfferStreams{
			EngineKey: runcontrol.OfferEngineKey{KeyID: gateEngine, PublicKey: base64.StdEncoding.EncodeToString(g.engineKey.Public().(ed25519.PublicKey))},
			Lanes: map[string]runcontrol.StreamLane{gateLane: {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
				Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 65536, WindowFrames: gateWindow, ResumeSeconds: 10, Class: "latency",
				Relay: "refused", Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 256, EverySeconds: 30}}},
			Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 2, RetainBytesPerSeat: 0},
		}}
	if g.retain != nil {
		lane := offer.Streams.Lanes[gateLane]
		lane.Retain, lane.Audit = g.retain, &runcontrol.StreamAudit{SampleRate: 1}
		offer.Streams.Lanes[gateLane] = lane
		offer.Streams.Limits.RetainBytesPerSeat = 2 * int64(g.retain.MaxBytes)
	}
	data, err := runcontrol.Encode(offer)
	if err != nil {
		g.t.Fatalf("the seat_offer does not validate: %v", err)
	}
	value, err := runcontrol.Decode(runcontrol.BuildSubject("testnet", "runtime", gateHotkey, "seat_offer"), data, runcontrol.DecodeOptions{})
	if err != nil {
		g.t.Fatal(err)
	}
	return value.(*runcontrol.SeatOffer)
}

func gateEngineScript(t *testing.T) string {
	t.Helper()
	script := `#!/bin/sh
if [ "$1" = image ] && [ "$2" = inspect ]; then printf '["%s"]\n' "$5"; exit 0; fi
[ "$1" = run ] || { echo "unexpected engine call: $*" >&2; exit 2; }
case " $* " in *" --network=none "*) ;; *) echo "the container must have no network" >&2; exit 3;; esac
for arg in "$@"; do
  case "$arg" in
    --mount=type=bind,src=*,dst=/action,readonly) ACT="${arg#--mount=type=bind,src=}"; ACT="${ACT%,dst=/action,readonly}";;
    --mount=type=bind,src=*,dst=/workspace) WS="${arg#--mount=type=bind,src=}"; WS="${WS%,dst=/workspace}";;
  esac
done
cd "$WS" || exit 1
exec python3 "$ACT/main.py"
`
	path := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func newGateWorker(t *testing.T, ctx context.Context, workerID, engine string, code []byte, codeSHA string, listen bool) *gateWorker {
	t.Helper()

	root, err := os.MkdirTemp("", "bw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	scratch, cache := filepath.Join(root, "s"), filepath.Join(root, "c")

	cached := filepath.Join(cache, "sha256", codeSHA)
	if err := os.MkdirAll(cached, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cached, "artifact"), code, 0o444); err != nil {
		t.Fatal(err)
	}
	public, nodeKey, _ := ed25519.GenerateKey(rand.Reader)
	identity := domain.Identity{WorkerID: workerID, NodeID: circuit.NodeID(public)}
	table, err := circuit.OpenTable(filepath.Join(root, "circuits.json"), identity)
	if err != nil {
		t.Fatal(err)
	}
	circuits, err := circuit.NewService(identity, nodeKey, table)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := ""
	if listen {
		if endpoint, err = circuits.Listen(ctx, "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	} else {
		circuits.Start(ctx)
	}
	lanes, err := computelanes.NewSeatLanes(scratch, identity.NodeID, func() computelanes.LaneCircuits { return circuits }, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	seats, err := computeseat.NewSeatHandler(computeseat.SeatConfig{
		Config: computehost.Config{ScratchRoot: scratch, CacheRoot: cache, OCIBinary: engine, RegistryHosts: []string{"registry.beam.example"},
			ActionRuntimeUnsigned: true},
		Transport: func() computeseat.ExchangeTransport { return circuits },
		Lanes:     func() computelanes.LaneHost { return lanes },
	})
	if err != nil {
		t.Fatal(err)
	}
	return &gateWorker{id: workerID, node: identity.NodeID, scratch: scratch, seats: seats,
		signals: computeseat.NewSignalHandler(scratch), lanes: lanes, circuits: circuits, endpoint: endpoint}
}

func gateCode(t *testing.T) []byte {
	t.Helper()
	files := [][2]string{}
	for _, name := range []string{"main.py", "beam_seat.py", "beam_stage.py"} {
		files = append(files, [2]string{name, stageFile(t, name)})
	}
	return actionArchive(t, files)
}

func stageFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "py-synthetic-stage", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func actionArchive(t *testing.T, files [][2]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	archive := tar.NewWriter(&buffer)
	for _, file := range files {
		if err := archive.WriteHeader(&tar.Header{Name: file[0], Mode: 0o644, Size: int64(len(file[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte(file[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func (g *streamGate) decode(messageType string, message map[string]any) any {
	g.t.Helper()
	data, err := json.Marshal(message)
	if err != nil {
		g.t.Fatal(err)
	}
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, messageType, "engine", data)
	if err != nil {
		g.t.Fatalf("%s does not validate: %v", messageType, err)
	}
	return value
}

func (g *streamGate) place(placement map[string]string, streams bool) {
	g.t.Helper()
	offer := g.seatOffer()
	if !streams {
		offer.Streams = nil
	}
	for shard := range gateShards {
		seatID := gateSeat(shard)
		g.placeSeat(seatID, "att_"+strconv.Itoa(shard), placement[seatID], int64(shard), offer.Streams)
	}
}

func (g *streamGate) placeSeat(seatID, attemptID, workerID string, rank int64, streams *runcontrol.SeatOfferStreams) {
	g.run.mu.Lock()
	defer g.run.mu.Unlock()
	g.placement[seatID], g.attempts[seatID] = workerID, attemptID
	g.run.seats[runSeatKey(gateRun, seatID)] = &runSeat{runID: gateRun, seatID: seatID, offerID: "offer_gate", groupID: "group_gate",
		role: "stage", lifetime: "session", runtime: "oci", trustLevel: "verified", executionID: "exe_" + seatID, attemptID: attemptID,
		attempt: 1, rank: rank, workerID: workerID, nodeID: g.control.workers[workerID].node,
		resources:      runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 268435456, ScratchBytes: 67108864},
		slots:          []runcontrol.OfferSlot{{Slot: gateSlot, Package: "@beam/py-synthetic-stage", Version: "1.0.0", ArtifactSHA256: g.codeSHA}},
		offerExpiresAt: time.Now().Add(time.Minute), leaseExpiresAt: time.Now().Add(time.Hour), invocations: map[string]string{},
		offerStreams: streams}
}

func (g *streamGate) seatStart(seatID string) *runcontrol.SeatStart {
	config := map[string]any{"seed": gateSeed, "frames": gateFrames, "frameBytes": gateBytes, "lane": gateLane, "window": gateWindow, "timeoutSeconds": 60}
	value := g.decode("seat_start", map[string]any{
		"type": "seat_start", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_start_" + seatID, "run_id": gateRun,
		"seat_id": seatID, "role": "stage", "lifetime": "session", "backend": "external-workers",
		"holder":    map[string]any{"kind": "orchestrator", "hotkey": strings.ToLower(gateHotkey), "attempt_id": g.attempts[seatID]},
		"plan_hash": gatePlanSum, "epoch": 1, "key_id": g.run.keyID, "engine_key_id": gateEngine, "object_channel_id": nil, "permissions": []any{},
		"slots": []any{map[string]any{"slot": gateSlot, "package": "@beam/py-synthetic-stage", "version": "1.0.0", "artifact_sha256": g.codeSHA,
			"descriptor": map[string]any{
				"sandbox":         map[string]any{"runtime": "oci", "oci_image": gateImage, "command": []any{"python3", "/action/main.py"}},
				"timeout_seconds": 600, "manifest_sha256": strings.Repeat("d", 64),
				"registry_artifact": map[string]any{"url": "https://registry.beam.example/v1/artifacts/" + g.codeSHA, "media_type": "application/x-tar",
					"size_bytes": len(g.code)}},
			"consumes": []any{}, "produces": []any{map[string]any{"port": "report", "optional": false, "action_port": "report", "kind": "artifact",
				"format": "application/json"}},
			"config": config}},
		"resources": map[string]any{"cpu_millis": 1000, "memory_bytes": 268435456, "scratch_bytes": 67108864},
		"session": map[string]any{"protocol": runcontrol.MemberRunProtocol, "features": []any{runcontrol.FeatureSeatSocket}, "config_version": 0,
			"steps": []any{map[string]any{"phase": "round", "step_id": gateStep, "slot": gateSlot, "duty": "compute"}}},
		"install": []any{}, "log_after": 0, "lease_expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	return value.(*runcontrol.SeatStart)
}

func directoryOf() map[string]any {
	seats := make([]any, gateShards)
	for shard := range gateShards {
		seats[shard] = map[string]any{"seat_id": gateSeat(shard), "role": "stage", "shard": shard, "range": []int{4 * shard, 4*shard + 4},
			"groups": map[string]any{}, "labels": map[string]any{"orchestrator": strings.Repeat("ab", 16)}, "holder": "orchestrator"}
	}
	return map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": gateRun, "epoch": 1, "shards": map[string]any{"stage": gateShards}, "seats": seats}
}

func (g *streamGate) seatStreams(shard int, key ed25519.PrivateKey) *runcontrol.SeatStreams {
	grants := []any{}
	for _, pair := range [][2]int{{shard - 1, shard}, {shard, shard + 1}} {
		if pair[0] < 0 || pair[1] >= gateShards {
			continue
		}
		grant := runstream.SignGrant(runstream.PairGrant{RunID: gateRun, Epoch: 1, Lane: gateLane, FromSeat: gateSeat(pair[0]), ToSeat: gateSeat(pair[1]),
			Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, gateEngine, key)
		grants = append(grants, map[string]any{"type": "pair_grant", "run_id": grant.RunID, "epoch": grant.Epoch, "lane": grant.Lane,
			"from_seat": grant.FromSeat, "to_seat": grant.ToSeat, "carrier": grant.Carrier, "not_after": grant.NotAfter,
			"engine_key_id": grant.EngineKeyID, "signature": grant.Signature})
	}
	value := g.decode("seat_streams", map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion,
		"message_id": "msg_streams_" + strconv.Itoa(shard) + "_" + hex.EncodeToString(key[:4]), "run_id": gateRun, "seat_id": gateSeat(shard),
		"epoch": 1, "directory": g.directory, "grants": grants})
	return value.(*runcontrol.SeatStreams)
}

func (g *streamGate) stepOpen(shard, round int) *runcontrol.SessionSignal {
	value := g.decode("session_signal", map[string]any{"type": "session_signal", "schema_version": runcontrol.MemberHostSchemaVersion,
		"message_id": "msg_open_" + strconv.Itoa(shard) + "_" + strconv.Itoa(round), "run_id": gateRun, "seat_id": gateSeat(shard), "epoch": 1,
		"self": map[string]any{"kind": "seat", "seat_id": gateSeat(shard), "backend": "external-workers", "hotkey": strings.ToLower(gateHotkey)},
		"frame": map[string]any{"type": "step.open", "phase": "round", "round": round, "step_id": gateStep, "slot": gateSlot, "duty": "compute",
			"inputs": []any{}, "deadline_at": nil, "config_version": 0},
		"artifacts": []any{}, "outputs": []any{}})
	return value.(*runcontrol.SessionSignal)
}

func (g *streamGate) stepClosed(shard, round int) *runcontrol.SessionSignal {
	value := g.decode("session_signal", map[string]any{"type": "session_signal", "schema_version": runcontrol.MemberHostSchemaVersion,
		"message_id": "msg_closed_" + strconv.Itoa(shard) + "_" + strconv.Itoa(round), "run_id": gateRun, "seat_id": gateSeat(shard), "epoch": 1,
		"self":      map[string]any{"kind": "seat", "seat_id": gateSeat(shard), "backend": "external-workers", "hotkey": strings.ToLower(gateHotkey)},
		"frame":     map[string]any{"type": "step.closed", "phase": "round", "round": round, "step_id": gateStep, "outcome": "barrier"},
		"artifacts": []any{}, "outputs": []any{}})
	return value.(*runcontrol.SessionSignal)
}

func (g *streamGate) entries(kind string, want int, match func(*runcontrol.Entry) bool) []*runcontrol.Entry {
	g.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		g.run.flushReports()
		g.run.flushStreamReceipts(g.ctx)
		var found []*runcontrol.Entry
		g.run.mu.Lock()
		items := make([]runcontrol.AppendItem, 0)
		for _, entry := range g.run.outbox[gateRun] {
			items = append(items, entry.item)
		}
		g.run.mu.Unlock()
		for _, item := range items {
			body, err := base64.StdEncoding.DecodeString(item.BodyBase64)
			if err != nil {
				g.t.Fatal(err)
			}
			entry, err := runcontrol.DecodeEntry(body)
			if err != nil {
				g.t.Fatalf("a signed entry does not validate: %v", err)
			}
			if !ed25519.Verify(g.run.key.Public().(ed25519.PublicKey), runLogSigningText(item), mustBase64(g.t, item.Signature)) {
				g.t.Fatalf("entry %s is not signed with the run-log key", entry.EntryID)
			}
			if entry.Kind == runcontrol.EntryMemberLeft {
				g.t.Fatalf("a seat left: %s", body)
			}
			if entry.Kind == kind && (match == nil || match(entry)) {
				found = append(found, entry)
			}
		}
		if len(found) >= want {
			return found
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("%d %s entries, want %d", len(found), kind, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runLogSigningText(item runcontrol.AppendItem) []byte {
	return []byte(runcontrol.LogSignatureDomain + "\n" + item.BodyHash)
}

func mustBase64(t *testing.T, text string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func pipelineChecksum48(t *testing.T, round int) float64 {
	t.Helper()
	script := "import sys; sys.dont_write_bytecode = True; sys.path.insert(0, sys.argv[1]); import beam_stage; " +
		"print(beam_stage.checksum48(beam_stage.pipeline_checksum(sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), int(sys.argv[5]), int(sys.argv[6]))))"
	output, err := exec.Command("python3", "-c", script, filepath.Join("testdata", "py-synthetic-stage"), gateSeed, strconv.Itoa(round),
		strconv.Itoa(gateFrames), strconv.Itoa(gateBytes), strconv.Itoa(gateShards)).CombinedOutput()
	if err != nil {
		t.Fatalf("pipeline_checksum: %v: %s", err, output)
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(string(output)), 64)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func (g *streamGate) start() {
	g.t.Helper()
	for shard := range gateShards {
		ack := g.run.handleSeatStart(g.ctx, g.seatStart(gateSeat(shard)))
		if !ack.Accepted {
			g.t.Fatalf("seat_start of %s refused: %+v", gateSeat(shard), ack.Error)
		}
	}
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	for shard := range gateShards {
		g.run.handleSeatStreams(g.ctx, g.seatStreams(shard, stranger))
	}
	for shard := range gateShards {
		g.run.handleSeatStreams(g.ctx, g.seatStreams(shard, g.engineKey))
	}
	g.entries(runcontrol.EntryMemberReady, gateShards, nil)
	canonical, _ := runcontrol.JCS(mustJSON(g.t, directoryOf()))
	for shard := range gateShards {
		workspace := runseat.WorkspaceDirectory(g.control.workers[g.placement[gateSeat(shard)]].scratch, g.attempts[gateSeat(shard)])
		if _, err := os.Stat(runseat.LaneSocketPath(workspace)); err != nil {
			g.t.Fatalf("%s: no seat socket: %v", gateSeat(shard), err)
		}

		deadline := time.Now().Add(30 * time.Second)
		for {
			staged, err := os.ReadFile(filepath.Join(workspace, "directory", "1.json"))
			if err == nil && bytes.Equal(staged, canonical) {
				break
			}
			if time.Now().After(deadline) {
				g.t.Fatalf("%s: the staged directory: %v", gateSeat(shard), err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (g *streamGate) round(round int) {
	t := g.t
	t.Helper()
	for shard := range gateShards {
		g.run.handleSessionSignal(g.ctx, g.stepOpen(shard, round))
		if g.closeAtOpen {
			g.run.handleSessionSignal(g.ctx, g.stepClosed(shard, round))
		}
	}
	outputs := g.entries(runcontrol.EntryOutputsPublished, gateShards, func(entry *runcontrol.Entry) bool {
		var payload runcontrol.OutputsPublished
		return json.Unmarshal(entry.Payload, &payload) == nil && payload.Round == int64(round)
	})
	for _, entry := range outputs {
		var payload runcontrol.OutputsPublished
		_ = json.Unmarshal(entry.Payload, &payload)
		if payload.Metrics["frames"] != gateFrames || payload.Units != gateFrames {
			t.Fatalf("round %d: %s reports %v (units %d)", round, payload.SeatID, payload.Metrics, payload.Units)
		}
		if payload.SeatID == gateSeat(gateShards-1) {
			if want := pipelineChecksum48(t, round); payload.Metrics["checksum48"] != want {
				t.Fatalf("round %d: the last shard's checksum48 %v, pipeline_checksum gives %v", round, payload.Metrics["checksum48"], want)
			}
			t.Logf("round %d: the last shard's checksum48 %v matches pipeline_checksum", round, payload.Metrics["checksum48"])
		}
	}
	receipts := g.entries(runcontrol.EntryStreamReceipts, 1, func(entry *runcontrol.Entry) bool {
		var payload runcontrol.StreamReceipts
		return json.Unmarshal(entry.Payload, &payload) == nil && payload.Round != nil && *payload.Round == int64(round) && rowsCover(payload)
	})
	g.checkReceipts(receipts[len(receipts)-1], round)
}

func rowsCover(payload runcontrol.StreamReceipts) bool {
	return len(payload.Lanes) == 2*(gateShards-1)
}

func (g *streamGate) checkReceipts(entry *runcontrol.Entry, round int) {
	t := g.t
	t.Helper()
	var payload runcontrol.StreamReceipts
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if entry.Author.Kind != "orchestrator" || entry.Author.SeatID != payload.SeatID || payload.Lanes[0].SeatID != payload.SeatID || entry.Author.KeyID != g.run.keyID {
		t.Fatalf("round %d: author %+v of rows %+v", round, entry.Author, payload.Lanes)
	}
	heads := map[string]string{}
	for _, row := range payload.Lanes {
		shard, _ := strconv.Atoi(strings.TrimPrefix(row.SeatID, "seat_stage_"))
		from, to := shard, shard+1
		if row.Dir == runcontrol.StreamDirIn {
			from, to = shard-1, shard
		}
		if row.Lane != gateLane || row.Frames != gateFrames || row.Bytes != gateFrames*gateBytes || row.Units != gateFrames || row.Lost != 0 ||
			from < 0 || to >= gateShards || (row.Dir == runcontrol.StreamDirOut && row.Peer != gateSeat(to)) || (row.Dir == runcontrol.StreamDirIn && row.Peer != gateSeat(from)) {
			t.Fatalf("round %d: row %+v", round, row)
		}
		heads[strconv.Itoa(from)+">"+strconv.Itoa(to)+" "+row.Dir] = row.ChainHead
	}
	for pair := range gateShards - 1 {
		key := strconv.Itoa(pair) + ">" + strconv.Itoa(pair+1)
		if heads[key+" out"] == "" || heads[key+" out"] != heads[key+" in"] {
			t.Fatalf("round %d: the chain heads of each pair's two ends differ: %v", round, heads)
		}
	}
	author := g.control.workers[g.placement[payload.SeatID]]
	held := filepath.Join(runseat.WorkspaceDirectory(author.scratch, g.attempts[payload.SeatID]), runseat.ArtifactPath(payload.Batch.Artifact.SHA256))
	var data []byte
	deadline := time.Now().Add(30 * time.Second)
	for {
		var err error
		if data, err = os.ReadFile(held); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("round %d: %s holds no batch: %v", round, payload.SeatID, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	batch, issues := runstream.ValidateReceiptBatch(data)
	if len(issues) > 0 || batch.SeatID != payload.SeatID || batch.Round == nil || *batch.Round != uint64(round) || int64(len(data)) != payload.Batch.Artifact.SizeBytes {
		t.Fatalf("round %d: %s's batch: %v", round, payload.SeatID, issues)
	}
	root, err := runstream.ReceiptBatchRoot(batch.Receipts)
	if err != nil || root != payload.Batch.MerkleRoot {
		t.Fatalf("round %d: the batch's Merkle root %s, the entry names %s", round, root, payload.Batch.MerkleRoot)
	}
	for _, receipt := range batch.Receipts {
		from := g.run.laneKey(gateRun, g.placement[receipt.FromSeat]).Public().(ed25519.PublicKey)
		to := g.run.laneKey(gateRun, g.placement[receipt.ToSeat]).Public().(ed25519.PublicKey)
		if sender, receiver := runstream.VerifyReceipt(gateRun, receipt, from, to); !sender || !receiver {
			t.Fatalf("round %d: a receipt of %s→%s is not signed with its Workers' lane keys", round, receipt.FromSeat, receipt.ToSeat)
		}
	}
	t.Logf("round %d: stream.receipts by %s: %d rows, batch %s (%d receipts, root %s) held by %s", round, payload.SeatID, len(payload.Lanes),
		payload.Batch.Artifact.SHA256[:12], len(batch.Receipts), payload.Batch.MerkleRoot[:12], payload.SeatID)
}

func TestGateOneThreeShardPipelineOnOneWorker(t *testing.T) {
	gate := newStreamGate(t, []string{"worker_gate"})
	placement := map[string]string{}
	for shard := range gateShards {
		placement[gateSeat(shard)] = "worker_gate"
	}
	gate.place(placement, true)
	gate.start()
	for round := 1; round <= gateRounds; round++ {
		gate.round(round)
	}
	if !slices.Contains(gate.run.seats[runSeatKey(gateRun, gateSeat(0))].start.Session.Features, runcontrol.FeatureSeatSocket) {
		t.Fatal("the seats ran without the seat-socket feature")
	}
}

func TestGateResultAfterStepClosed(t *testing.T) {
	gate := newStreamGate(t, []string{"worker_gate"})
	gate.closeAtOpen = true
	placement := map[string]string{}
	for shard := range gateShards {
		placement[gateSeat(shard)] = "worker_gate"
	}
	gate.place(placement, true)
	gate.start()
	for round := 1; round <= gateRounds; round++ {
		gate.round(round)
	}
}

func TestLaneSeatRefusedWithoutOfferStreams(t *testing.T) {
	gate := newStreamGate(t, []string{"worker_gate"})
	gate.place(map[string]string{gateSeat(0): "worker_gate", gateSeat(1): "worker_gate", gateSeat(2): "worker_gate"}, false)
	ack := gate.run.handleSeatStart(gate.ctx, gate.seatStart(gateSeat(0)))
	if ack.Accepted || ack.Error == nil || ack.Error.Code != "protocol_unsupported" {
		t.Fatalf("ack %+v", ack)
	}
}

func (g *streamGate) exchangeOffer(streams bool) []byte {
	g.t.Helper()
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	placed := slices.Sorted(maps.Keys(g.attempts))
	seats := make([]any, len(placed))
	for rank, seatID := range placed {
		seats[rank] = map[string]any{"seat_id": seatID, "attempt_id": g.attempts[seatID], "group_id": "group_gate", "rank": rank}
	}
	details := map[string]any{"run_id": gateRun, "hotkey": gateHotkey, "seats": seats, "expires_at": expires,
		"limits": map[string]any{"max_file_bytes": 1 << 30, "total_bytes_budget": 1 << 36, "inbox_max_bytes": 1 << 32}}
	if streams {
		details["protocols"] = []string{runseat.ExchangeProtocol, runseat.StreamProtocol}
	}
	return mustJSON(g.t, map[string]any{"type": "room_workload_offer", "schema_version": "room-workload/v1", "kind": "action.exchange",
		"workload_id": "x-" + gateRun, "room_id": "room_gate", "channel_id": gateRun, "source_member_id": gateHotkey,
		"destination_snapshot": map[string]any{"snapshot_version": 1, "targets": []any{}}, "authorization_epoch": 1, "plan_epoch": 1,
		"unit_id": gateHotkey, "epoch": 1, "attempt": 1, "required_capacity": map[string]any{"capability": "action.exchange", "units": len(seats)},
		"path_authorizations": map[string]any{"source": map[string]any{"path_id": "x-" + gateRun, "role": "source", "protocol": runseat.ExchangeProtocol,
			"expires_at": expires, "coordinator_signature": "dhJpKOEe4McTa3aYBYb7WTfDYdD4VxBBEEd1XGWg4U0"}, "targets": []any{}},
		"offer_expires_at": time.Now().Add(15 * time.Second).UTC().Format(time.RFC3339Nano), "details": details})
}

func (g *streamGate) admitted() map[string]any {
	g.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		g.reporter.mu.Lock()
		for _, report := range g.reporter.reports {
			if report["message_type"] == "room_workload_provisioning_result" {
				g.reporter.mu.Unlock()
				return report
			}
		}
		g.reporter.mu.Unlock()
		if time.Now().After(deadline) {
			g.t.Fatal("the exchange session got no provisioning result")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGateTwoPipelineOverTheCircuit(t *testing.T) {
	gate := newStreamGate(t, []string{"worker_a", "worker_b"})
	gate.place(map[string]string{gateSeat(0): "worker_a", gateSeat(1): "worker_b", gateSeat(2): "worker_a"}, true)
	gate.start()
	gate.run.HandleExchangeOffer(gate.ctx, gate.exchangeOffer(true))
	if result := gate.admitted(); result["admitted"] != true {
		t.Fatalf("the exchange session is refused: %v", result)
	}
	plans := gate.control.workers["worker_a"].circuits.Plans()
	if len(plans) != 1 || plans[0].CircuitID != runExchangeCircuitID(gateRun) || len(plans[0].Peers) != 2 {
		t.Fatalf("worker_a's circuit plans: %+v", plans)
	}
	for round := 1; round <= gateRounds; round++ {
		gate.round(round)
	}
}

func TestGateTwoPipelineOverAReverseDialledCircuit(t *testing.T) {
	gate := newStreamGateWith(t, []string{"worker_a", "worker_b"}, gateCode, map[string]bool{"worker_b": true})
	gate.place(map[string]string{gateSeat(0): "worker_a", gateSeat(1): "worker_b", gateSeat(2): "worker_a"}, true)
	gate.start()
	gate.run.HandleExchangeOffer(gate.ctx, gate.exchangeOffer(true))
	if result := gate.admitted(); result["admitted"] != true {
		t.Fatalf("the exchange session is refused: %v", result)
	}
	plans := gate.control.workers["worker_b"].circuits.Plans()
	if len(plans) != 1 || len(plans[0].Peers) != 2 {
		t.Fatalf("worker_b's circuit plans: %+v", plans)
	}
	home, _ := plans[0].Peer(gate.control.workers["worker_b"].node)
	if !home.DialOnly() {
		t.Fatalf("worker_b is not dial_only in the run circuit: %+v", home)
	}
	if !gate.run.reverseDial() {
		t.Fatal("the orchestrator does not link by reverse dial")
	}
	for round := 1; round <= gateRounds; round++ {
		gate.round(round)
	}

	if rule, _ := gate.control.workers["worker_a"].circuits.LinkRule(plans[0].CircuitID, gate.control.workers["worker_b"].node); rule != circuit.LinkWait {
		t.Fatalf("worker_a's link rule with the home Worker: %v, want wait", rule)
	}
}

func TestRunCircuitLeavesOutDialOnlyWorkersWithoutReverseDial(t *testing.T) {
	gate := newStreamGateWith(t, []string{"worker_a", "worker_b"}, gateCode, map[string]bool{"worker_b": true})
	observation, _ := gate.run.registry.Observation("worker_a")
	observation.Capabilities = []string{runseat.Capability}
	if err := gate.run.registry.UpdateObservation(observation, time.Now()); err != nil {
		t.Fatal(err)
	}
	gate.place(map[string]string{gateSeat(0): "worker_a", gateSeat(1): "worker_b", gateSeat(2): "worker_a"}, true)
	gate.run.HandleExchangeOffer(gate.ctx, gate.exchangeOffer(true))
	if plans := gate.control.workers["worker_a"].circuits.Plans(); len(plans) != 0 {
		t.Fatalf("a circuit with a dial_only Worker and an older one: %+v", plans)
	}
	if gate.run.reverseDial() {
		t.Fatal("reverse dial with an older Worker")
	}
}

func TestExchangeOfferProtocols(t *testing.T) {
	gate := newStreamGate(t, []string{"worker_a", "worker_b"})
	gate.place(map[string]string{gateSeat(0): "worker_a", gateSeat(1): "worker_b", gateSeat(2): "worker_a"}, true)
	var offer map[string]any
	_ = json.Unmarshal(gate.exchangeOffer(true), &offer)
	offer["details"].(map[string]any)["protocols"] = []string{runseat.StreamProtocol}
	gate.run.HandleExchangeOffer(gate.ctx, mustJSON(t, offer))
	if len(gate.reporter.reports) != 0 {
		t.Fatalf("an offer listing only the stream protocol is answered: %v", gate.reporter.reports)
	}
}
