//go:build unix

package lanes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	pipelineRun          = "drun_pipe"
	pipelineCircuit      = "xch_drun_pipe"
	pipelineForward      = "activations"
	pipelineBackward     = "gradients"
	pipelineMicrobatches = 64
	pipelineFrameBytes   = 256
	pipelineMarkerLimit  = 4096
)

func pipelineKey(kind, origin, index int) uint64 {
	return uint64(kind)<<62 | uint64(origin)<<32 | uint64(index)
}

func TestLanePipelineEveryPairEndsItsRound(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workers := []*circuitWorker{newCircuitWorker(t, ctx, "worker_1"), newCircuitWorker(t, ctx, "worker_2"), newCircuitWorker(t, ctx, "worker_3")}

	sort.Slice(workers, func(i, j int) bool { return workers[i].identity.NodeID < workers[j].identity.NodeID })
	low, packed, high := workers[0], workers[1], workers[2]
	holder := map[string]*circuitWorker{"s0": packed, "s1": packed, "s2": high, "s3": low}
	shard := map[string]int{"s0": 0, "s1": 1, "s2": 0, "s3": 1}
	seats := []string{"s0", "s1", "s2", "s3"}

	token, _ := circuit.NewToken()
	plan := circuit.Plan{CircuitID: pipelineCircuit, WorkloadID: pipelineCircuit, PlanVersion: 1, Token: token, IssuedAt: time.Now(),
		ExpiresAt: time.Now().Add(time.Hour)}
	for _, worker := range workers {
		plan.Peers = append(plan.Peers, circuit.Peer{WorkerID: worker.identity.WorkerID, NodeID: worker.identity.NodeID, Endpoint: worker.endpoint})
	}
	for _, worker := range workers {
		if err := worker.service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}

	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	laneSeeds := map[*circuitWorker][]byte{}
	for _, worker := range workers {
		seed := make([]byte, ed25519.SeedSize)
		_, _ = rand.Read(seed)
		laneSeeds[worker] = seed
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
	for _, name := range []string{pipelineBackward, pipelineForward} {
		for _, pair := range runcontrol.LanePairs(directory.LaneDirectory(), rules, name) {
			grant := runstream.SignGrant(runstream.PairGrant{RunID: pipelineRun, Epoch: 1, Lane: name, FromSeat: pair.From, ToSeat: pair.To,
				Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", engine)
			encoded := map[string]any{"type": "pair_grant", "run_id": pipelineRun, "epoch": 1, "lane": name, "from_seat": pair.From,
				"to_seat": pair.To, "carrier": "circuit", "not_after": grant.NotAfter, "engine_key_id": "engine_k", "signature": grant.Signature}
			grantsOf[pair.From] = append(grantsOf[pair.From], encoded)
			grantsOf[pair.To] = append(grantsOf[pair.To], encoded)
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

	for _, seat := range []string{"s3", "s2", "s1", "s0"} {
		worker := holder[seat]
		encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_" + seat,
			"run_id": pipelineRun, "seat_id": seat, "epoch": 1, "directory": directoryRef, "grants": grantsOf[seat]})
		value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
		if err != nil {
			t.Fatal(err)
		}
		peers := map[string]runseat.LanePeer{}
		for _, other := range seats {
			peers[other] = runseat.LanePeer{NodeID: holder[other].identity.NodeID,
				LaneKey: base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(laneSeeds[holder[other]]).Public().(ed25519.PublicKey))}
		}
		if err := worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: pipelineRun, SeatID: seat, AttemptID: "att_" + seat,
			Streams: *value.(*runcontrol.SeatStreams), Peers: peers, Circuit: pipelineCircuit}); err != nil {
			t.Fatal(err)
		}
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
	var failures []error
	for range seats {
		if err := <-results; err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		t.Fatalf("round 1 did not end on every seat: %v", failures)
	}
}

type pipelineProgram struct {
	t       *testing.T
	seat    string
	conn    net.Conn
	records chan map[string]any
	blocked map[string]bool
}

func connectPipelineProgram(t *testing.T, seat, workspace string) *pipelineProgram {
	t.Helper()

	short := os.TempDir()
	if len(short) > 40 {
		short = "/tmp"
	}
	link, err := os.MkdirTemp(short, "bp")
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
	program := &pipelineProgram{t: t, seat: seat, conn: conn, records: make(chan map[string]any, 4096), blocked: map[string]bool{}}
	go func() {
		defer close(program.records)
		for {
			header, payload, err := runstream.ReadSocketRecord(conn, -1)
			if err != nil {
				return
			}
			var record map[string]any
			if json.Unmarshal(header, &record) == nil {
				record["payload_bytes"] = len(payload)
				program.records <- record
			}
		}
	}()
	return program
}

func (p *pipelineProgram) write(header any, payload []byte) error {
	record, err := runstream.EncodeSocketRecord(header, payload)
	if err != nil {
		return err
	}
	_, err = p.conn.Write(record)
	return err
}

func (p *pipelineProgram) send(lane string, key uint64, payload []byte, events *[]map[string]any, deadline time.Time) (map[string]any, error) {
	if err := p.write(runstream.SocketSend{Type: runstream.SocketSendType, Lane: lane, Key: strconv.FormatUint(key, 10)}, payload); err != nil {
		return nil, err
	}
	for {
		select {
		case record, open := <-p.records:
			if !open {
				return nil, fmt.Errorf("%s: the seat socket closed", p.seat)
			}
			switch record["type"] {
			case runstream.SocketSentType, runstream.SocketBlockedType:
				return record, nil
			}
			*events = append(*events, record)
		case <-time.After(time.Until(deadline)):
			return nil, fmt.Errorf("%s: no answer to a send", p.seat)
		}
	}
}

func (p *pipelineProgram) round(origin, shard int, upstream, downstream []string) error {
	deadline := time.Now().Add(5 * time.Second)
	if err := p.write(runstream.SocketRead{Type: runstream.SocketReadType, Frames: runstream.SocketMaxReadFrames}, nil); err != nil {
		return err
	}
	type pending struct {
		key     uint64
		payload []byte
	}
	queues := map[string][]pending{}
	owed := map[uint64]bool{}
	if shard == 0 {
		for index := range pipelineMicrobatches {
			key := pipelineKey(1, origin, index)
			queues[pipelineForward] = append(queues[pipelineForward], pending{key, make([]byte, pipelineFrameBytes)})
			owed[key] = true
		}
	}
	ended, covered := map[string]bool{}, map[string]bool{}
	markers := 0
	var events []map[string]any
	done := func() bool {
		if len(queues[pipelineForward]) > 0 || len(queues[pipelineBackward]) > 0 || len(owed) > 0 {
			return false
		}
		for _, seat := range upstream {
			if !ended[seat] {
				return false
			}
		}
		for _, seat := range downstream {
			if !covered[seat] {
				return false
			}
		}
		return true
	}
	handle := func(record map[string]any) error {
		switch record["type"] {
		case runstream.SocketReadyType:
			delete(p.blocked, record["lane"].(string))
		case runstream.SocketLostType:
			return fmt.Errorf("%s: lost %v", p.seat, record)
		case runstream.SocketFrameType:
			key, _ := strconv.ParseUint(record["key"].(string), 10, 64)
			lane, from := record["lane"].(string), record["from"].(string)
			switch {
			case key>>62 == 2:
				ended[from] = true
			case lane == pipelineForward:
				queues[pipelineBackward] = append(queues[pipelineBackward], pending{key, make([]byte, pipelineFrameBytes)})
			default:
				delete(owed, key)
			}
		}
		return nil
	}
	for !done() {
		for _, lane := range []string{pipelineBackward, pipelineForward} {
			for len(queues[lane]) > 0 && !p.blocked[lane] {
				answer, err := p.send(lane, queues[lane][0].key, queues[lane][0].payload, &events, deadline)
				if err != nil {
					return err
				}
				if answer["type"] == runstream.SocketBlockedType {
					p.blocked[lane] = true
					break
				}
				queues[lane] = queues[lane][1:]
			}
		}
		upstreamEnded := true
		for _, seat := range upstream {
			upstreamEnded = upstreamEnded && ended[seat]
		}
		if shard == 0 && upstreamEnded && !p.blocked[pipelineForward] && len(queues[pipelineForward]) == 0 {
			for budget := 4 * len(downstream); budget > 0 && len(covered) < len(downstream); budget-- {
				if markers >= pipelineMarkerLimit {
					return fmt.Errorf("%s: %d end markers reached only %v of %v", p.seat, markers, keys(covered), downstream)
				}
				answer, err := p.send(pipelineForward, pipelineKey(2, origin, markers), nil, &events, deadline)
				if err != nil {
					return err
				}
				if answer["type"] == runstream.SocketBlockedType {
					p.blocked[pipelineForward] = true
					break
				}
				markers++
				covered[answer["to"].(string)] = true
			}
		}
		for _, record := range events {
			if err := handle(record); err != nil {
				return err
			}
		}
		events = events[:0]
		if done() {
			break
		}
		select {
		case record, open := <-p.records:
			if !open {
				return fmt.Errorf("%s: the seat socket closed", p.seat)
			}
			if err := handle(record); err != nil {
				return err
			}
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s (shard %d): the round did not end: %d/%d upstream ended, %d gradients owed, %v of %v downstream marked",
				p.seat, shard, len(ended), len(upstream), len(owed), keys(covered), downstream)
		}
	}
	return nil
}

func keys(set map[string]bool) []string {
	list := make([]string, 0, len(set))
	for key := range set {
		list = append(list, key)
	}
	slices.Sort(list)
	return list
}
