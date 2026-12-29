//go:build unix

package lanes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	collectiveRun     = "drun_cohort"
	collectiveCircuit = "xch_drun_cohort"
	collectiveName    = "cohort-avg"
	collectiveBlock   = 1000
)

func TestLaneCollectiveWithoutLanesOnWorkers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workers := []*circuitWorker{newCircuitWorker(t, ctx, "worker_1"), newCircuitWorker(t, ctx, "worker_2")}
	sort.Slice(workers, func(i, j int) bool { return workers[i].identity.NodeID < workers[j].identity.NodeID })
	holder := map[string]*circuitWorker{"s0": workers[0], "s1": workers[0], "s2": workers[1]}
	seats := []string{"s0", "s1", "s2"}

	token, _ := circuit.NewToken()
	plan := circuit.Plan{CircuitID: collectiveCircuit, WorkloadID: collectiveCircuit, PlanVersion: 1, Token: token, IssuedAt: time.Now(),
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
	offer := runcontrol.SeatOfferStreams{
		EngineKey:   runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes:       map[string]runcontrol.StreamLane{},
		Groups:      map[string]runcontrol.StreamGroup{"cohort": {Role: "cohort"}},
		Collectives: map[string]runcontrol.LaneCollective{collectiveName: {Group: "cohort", Op: "allreduce", Combine: "program", Medium: "lane", MaxBytes: 1 << 20}},
	}

	encodedOffer, err := json.Marshal(offer)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encodedOffer, []byte(`"limits"`)) {
		t.Fatalf("an offer without lanes carries limits: %s", encodedOffer)
	}
	if err := (runseat.Streams{SeatOfferStreams: runcontrol.SeatOfferStreams{EngineKey: offer.EngineKey, Lanes: map[string]runcontrol.StreamLane{}},
		LaneKey: hex.EncodeToString(laneSeeds[workers[0]])}).Validate(); err == nil {
		t.Fatal("a lane seat with neither a lane nor a lane collective is served")
	}

	directory := runcontrol.RunDirectory{Schema: runcontrol.RunDirectorySchema, RunID: collectiveRun, Epoch: 1, Shards: map[string]int64{}}
	for _, seat := range seats {
		directory.Seats = append(directory.Seats, runcontrol.DirectorySeat{SeatID: seat, Role: "cohort", Groups: map[string]string{"cohort": "0"}, Holder: "orchestrator"})
	}
	rules := map[string]runcontrol.CollectiveRule{collectiveName: {Group: "cohort"}}

	grantsOf := map[string][]any{}
	for _, pair := range runcontrol.CollectivePairs(directory.LaneDirectory(), rules, collectiveName) {
		grant := runstream.SignGrant(runstream.PairGrant{RunID: collectiveRun, Epoch: 1, Lane: collectiveName, FromSeat: pair.From, ToSeat: pair.To,
			Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", engine)
		encoded := map[string]any{"type": "pair_grant", "run_id": collectiveRun, "epoch": 1, "lane": collectiveName, "from_seat": pair.From,
			"to_seat": pair.To, "carrier": "circuit", "not_after": grant.NotAfter, "engine_key_id": "engine_k", "signature": grant.Signature}
		grantsOf[pair.From] = append(grantsOf[pair.From], encoded)
		grantsOf[pair.To] = append(grantsOf[pair.To], encoded)
	}

	directoryRef := computetest.NewDirectoryServer(t).Put(t, collectiveRun, directory)

	programs := map[string]*pipelineProgram{}
	workspaces := map[string]string{}
	for _, seat := range seats {
		worker := holder[seat]
		attempt := "att_" + seat
		workspace := runseat.WorkspaceDirectory(worker.scratch, attempt)
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		workspaces[seat] = workspace
		if err := worker.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: collectiveRun, SeatID: seat, AttemptID: attempt, Workspace: workspace,
			Streams: runseat.Streams{SeatOfferStreams: offer, LaneKey: hex.EncodeToString(laneSeeds[worker])}}); err != nil {
			t.Fatal(err)
		}
		programs[seat] = connectPipelineProgram(t, seat, workspace)
	}
	for _, seat := range seats {
		worker := holder[seat]
		encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_" + seat,
			"run_id": collectiveRun, "seat_id": seat, "epoch": 1, "directory": directoryRef, "grants": grantsOf[seat]})
		value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
		if err != nil {
			t.Fatal(err)
		}
		peers := map[string]runseat.LanePeer{}
		for _, other := range seats {
			peers[other] = runseat.LanePeer{NodeID: holder[other].identity.NodeID,
				LaneKey: base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(laneSeeds[holder[other]]).Public().(ed25519.PublicKey))}
		}
		if err := worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: collectiveRun, SeatID: seat, AttemptID: "att_" + seat,
			Streams: *value.(*runcontrol.SeatStreams), Peers: peers, Circuit: collectiveCircuit}); err != nil {
			t.Fatal(err)
		}
	}

	blocks := map[string][]byte{}
	expected := make([]byte, collectiveBlock)
	for index, seat := range seats {
		block := make([]byte, collectiveBlock)
		for word := 0; word < collectiveBlock/4; word++ {
			binary.LittleEndian.PutUint32(block[4*word:], uint32(0xF0000000+word*7+index*1_000_003))
		}
		blocks[seat] = block
		addWords(expected, block)
	}
	results := make(chan error, len(seats))
	for _, seat := range seats {
		go func() { results <- programs[seat].allreduce(workspaces[seat], blocks[seat], expected) }()
	}
	var failures []error
	for range seats {
		if err := <-results; err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		t.Fatalf("the allreduce did not end with the sum on every seat: %v", failures)
	}
}

func addWords(dst, src []byte) {
	for offset := 0; offset+4 <= len(dst); offset += 4 {
		binary.LittleEndian.PutUint32(dst[offset:], binary.LittleEndian.Uint32(dst[offset:])+binary.LittleEndian.Uint32(src[offset:]))
	}
}

func (p *pipelineProgram) allreduce(workspace string, block, expected []byte) error {
	deadline := time.After(10 * time.Second)
	for directory := false; !directory; {
		select {
		case record, open := <-p.records:
			if !open {
				return fmt.Errorf("%s: the seat socket closed before its directory", p.seat)
			}
			directory = record["type"] == runstream.SocketDirectoryType
		case <-deadline:
			return fmt.Errorf("%s: no directory", p.seat)
		}
	}
	if err := os.MkdirAll(filepath.Join(workspace, "data"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(workspace, "data", "block"), block, 0o600); err != nil {
		return err
	}
	if err := p.write(runstream.SocketCollective{Type: runstream.SocketCollectiveType, Name: collectiveName, Tag: "r1", Path: "data/block"}, nil); err != nil {
		return err
	}
	combined := 0
	for {
		select {
		case record, open := <-p.records:
			if !open {
				return fmt.Errorf("%s: the seat socket closed during the call", p.seat)
			}
			switch record["type"] {
			case runstream.SocketCombineRequestType:
				chunks, _ := record["chunks"].([]any)
				var sum []byte
				for _, chunk := range chunks {
					data, err := os.ReadFile(filepath.Join(workspace, chunk.(string)))
					if err != nil {
						return err
					}
					if sum == nil {
						sum = make([]byte, len(data))
					}
					addWords(sum, data)
				}
				combined++
				path := fmt.Sprintf("data/combined-%d", combined)
				if err := os.WriteFile(filepath.Join(workspace, path), sum, 0o600); err != nil {
					return err
				}
				if err := p.write(runstream.SocketCombineDone{Type: runstream.SocketCombineDoneType, Name: collectiveName, Tag: "r1", Path: path}, nil); err != nil {
					return err
				}
			case runstream.SocketCollectiveFailedType:
				return fmt.Errorf("%s: collective.failed %v", p.seat, record["reason"])
			case runstream.SocketCollectiveDoneType:
				result, err := os.ReadFile(filepath.Join(workspace, record["path"].(string)))
				if err != nil {
					return err
				}
				if !bytes.Equal(result, expected) {
					return fmt.Errorf("%s: the allreduce's result is not the sum of the blocks", p.seat)
				}
				if combined != 2 {
					return fmt.Errorf("%s: %d combine requests, want P - 1 = 2", p.seat, combined)
				}
				return nil
			}
		case <-deadline:
			return fmt.Errorf("%s: the call did not end", p.seat)
		}
	}
}
