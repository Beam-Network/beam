//go:build unix

package lanes

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type circuitWorker struct {
	identity domain.Identity
	service  *circuit.Service
	endpoint string
	lanes    *SeatLanes
	scratch  string
}

func newCircuitWorker(t *testing.T, ctx context.Context, name string) *circuitWorker {
	t.Helper()
	root, err := os.MkdirTemp("", "bc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	public, key, _ := ed25519.GenerateKey(rand.Reader)
	identity := domain.Identity{WorkerID: name, NodeID: circuit.NodeID(public)}
	table, err := circuit.OpenTable(filepath.Join(root, "circuits.json"), identity)
	if err != nil {
		t.Fatal(err)
	}
	service, err := circuit.NewService(identity, key, table)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := service.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(root, "s")
	lanes, err := NewSeatLanes(scratch, identity.NodeID, func() LaneCircuits { return service }, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	return &circuitWorker{identity: identity, service: service, endpoint: endpoint, lanes: lanes, scratch: lanes.scratch}
}

func writeRecord(t *testing.T, w io.Writer, kind byte, body []byte) {
	t.Helper()
	header := make([]byte, 5)
	header[0] = kind
	binary.BigEndian.PutUint32(header[1:], uint32(len(body)))
	if _, err := w.Write(append(header, body...)); err != nil {
		t.Fatal(err)
	}
}

func readControl(r *bufio.Reader) (any, error) {
	for {
		header := make([]byte, 5)
		if _, err := io.ReadFull(r, header); err != nil {
			return nil, err
		}
		body := make([]byte, binary.BigEndian.Uint32(header[1:]))
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		if header[0] != runstream.RecordControl {
			continue
		}
		message, issues := runstream.DecodeControl(body)
		if len(issues) > 0 {
			return nil, issues
		}
		return message, nil
	}
}

func TestCircuitLinksRefuseWhatNoGrantNames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b, outsider := newCircuitWorker(t, ctx, "worker_a"), newCircuitWorker(t, ctx, "worker_b"), newCircuitWorker(t, ctx, "worker_c")
	const run, circuitID = "drun_c", "xch_drun_c"
	token, _ := circuit.NewToken()
	plan := circuit.Plan{CircuitID: circuitID, WorkloadID: circuitID, PlanVersion: 1, Token: token, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		Peers: []circuit.Peer{{WorkerID: "worker_a", NodeID: a.identity.NodeID, Endpoint: a.endpoint}, {WorkerID: "worker_b", NodeID: b.identity.NodeID, Endpoint: b.endpoint}}}
	for _, worker := range []*circuitWorker{a, b} {
		if err := worker.service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}
	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	laneKeys := map[string][]byte{"worker_a": make([]byte, 32), "worker_b": make([]byte, 32)}
	_, _ = rand.Read(laneKeys["worker_a"])
	_, _ = rand.Read(laneKeys["worker_b"])
	streams := func(worker string) runseat.Streams {
		return runseat.Streams{SeatOfferStreams: runcontrol.SeatOfferStreams{
			EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
			Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
				Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 1024, WindowFrames: 2, ResumeSeconds: 10, Class: "latency",
				Relay: "refused", Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 16, EverySeconds: 30}}},
			Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 2}}, LaneKey: hex.EncodeToString(laneKeys[worker])}
	}
	lanePeer := func(worker *circuitWorker, name string) runseat.LanePeer {
		return runseat.LanePeer{NodeID: worker.identity.NodeID,
			LaneKey: base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(laneKeys[name]).Public().(ed25519.PublicKey))}
	}
	directory := computetest.NewDirectoryServer(t).Put(t, run, map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": run, "epoch": 1,
		"shards": map[string]any{"stage": 2}, "seats": []any{
			map[string]any{"seat_id": "seat_0", "role": "stage", "shard": 0, "range": []int{0, 1}, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"},
			map[string]any{"seat_id": "seat_1", "role": "stage", "shard": 1, "range": []int{1, 2}, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"},
		}})
	grant := runstream.SignGrant(runstream.PairGrant{RunID: run, Epoch: 1, Lane: "fwd", FromSeat: "seat_0", ToSeat: "seat_1",
		Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", engine)
	seatStreams := func(seat string) runcontrol.SeatStreams {
		encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_" + seat,
			"run_id": run, "seat_id": seat, "epoch": 1, "directory": directory, "grants": []any{map[string]any{"type": "pair_grant", "run_id": run,
				"epoch": 1, "lane": "fwd", "from_seat": "seat_0", "to_seat": "seat_1", "carrier": "circuit", "not_after": grant.NotAfter,
				"engine_key_id": "engine_k", "signature": grant.Signature}}})
		value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
		if err != nil {
			t.Fatal(err)
		}
		return *value.(*runcontrol.SeatStreams)
	}
	for _, seat := range []struct {
		worker *circuitWorker
		name   string
		seat   string
		peer   string
		of     *circuitWorker
		ofName string
	}{{a, "worker_a", "seat_0", "seat_1", b, "worker_b"}, {b, "worker_b", "seat_1", "seat_0", a, "worker_a"}} {
		attempt := "att_" + seat.seat
		workspace := runseat.WorkspaceDirectory(seat.worker.scratch, attempt)
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := seat.worker.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: run, SeatID: seat.seat, AttemptID: attempt, Workspace: workspace,
			Streams: streams(seat.name)}); err != nil {
			t.Fatal(err)
		}
		if err := seat.worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: run, SeatID: seat.seat, AttemptID: attempt, Streams: seatStreams(seat.seat),
			Peers: map[string]runseat.LanePeer{seat.peer: lanePeer(seat.of, seat.ofName)}, Circuit: circuitID}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := outsider.service.Dial(ctx, circuitID, a.identity.NodeID, circuit.OpenRequest{Protocol: runseat.StreamProtocol,
		Metadata: map[string]string{circuitRun: run}}); err == nil {
		t.Fatal("a node outside the plan dialed the run's circuit")
	}

	open := func() (*circuit.Conn, *bufio.Reader) {
		conn, err := b.service.Dial(ctx, circuitID, a.identity.NodeID, circuit.OpenRequest{Protocol: runseat.StreamProtocol,
			Metadata: map[string]string{circuitRun: run}})
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		return conn, bufio.NewReader(conn)
	}
	hello := func(grants []runstream.PairGrant) []byte {
		data, err := runstream.EncodeControl(&runstream.Hello{Type: runstream.TypeHello, SchemaVersion: runstream.SchemaVersion, RunID: run,
			FromHost: b.identity.NodeID, ToHost: a.identity.NodeID, Carrier: runstream.CarrierCircuit, Nonce: hex.EncodeToString(make([]byte, 16)), Grants: grants})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	forged := runstream.SignGrant(runstream.PairGrant{RunID: run, Epoch: 1, Lane: "fwd", FromSeat: "seat_1", ToSeat: "seat_0",
		Carrier: runstream.CarrierCircuit, NotAfter: grant.NotAfter}, "engine_k", stranger)
	conn, reader := open()
	writeRecord(t, conn, runstream.RecordControl, hello([]runstream.PairGrant{forged}))
	for {
		_, err := readControl(reader)
		if timeout, ok := err.(interface{ Timeout() bool }); ok && timeout.Timeout() {
			t.Fatal("A kept the link of a hello with a forged grant")
		}
		if err != nil {
			break
		}
	}
	_ = conn.Close()

	conn, reader = open()
	defer conn.Close()
	writeRecord(t, conn, runstream.RecordControl, hello([]runstream.PairGrant{}))
	if message, err := readControl(reader); err != nil {
		t.Fatalf("A answered no hello: %v", err)
	} else if _, ok := message.(*runstream.Hello); !ok {
		t.Fatalf("A answered %T, not a hello", message)
	}
	opened, err := runstream.EncodeControl(&runstream.Open{Type: runstream.TypeOpen, Lane: "fwd", FromSeat: "seat_1", ToSeat: "seat_0", Epoch: 1,
		StreamID: hex.EncodeToString([]byte("0123456789abcdef"))})
	if err != nil {
		t.Fatal(err)
	}
	writeRecord(t, conn, runstream.RecordControl, opened)
	for {
		message, err := readControl(reader)
		if err != nil {
			t.Fatalf("A did not refuse the open: %v", err)
		}
		if closed, ok := message.(*runstream.Close); ok {
			if closed.Reason != runstream.CloseGrantRefused || closed.FromSeat != "seat_1" || closed.ToSeat != "seat_0" {
				t.Fatalf("close %+v", closed)
			}
			return
		}
	}
}
