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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestSeatLanesCheckSeatStreams(t *testing.T) {
	root, err := os.MkdirTemp("", "bl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	lanes, err := NewSeatLanes(root, "node_lanes_test", nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	seed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(seed)
	streams := runseat.Streams{SeatOfferStreams: runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
			Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 1024, WindowFrames: 2, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 16, EverySeconds: 30}}},
		Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 2}}, LaneKey: hex.EncodeToString(seed)}
	ctx := context.Background()
	workspace := runseat.WorkspaceDirectory(lanes.scratch, "att_0")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_0", Workspace: filepath.Join(root, "elsewhere"),
		Streams: streams}); err == nil {
		t.Fatal("a workspace outside the seat's is served")
	}
	if err := lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_0", Workspace: workspace, Streams: streams}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runseat.LaneSocketPath(workspace)); err != nil {
		t.Fatalf("no seat socket: %v", err)
	}
	directory := computetest.NewDirectoryServer(t).Put(t, "drun_l", map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": "drun_l", "epoch": 1,
		"shards": map[string]any{"stage": 3}, "seats": []any{
			map[string]any{"seat_id": "seat_0", "role": "stage", "shard": 0, "range": []int{0, 1}, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"},
			map[string]any{"seat_id": "seat_1", "role": "stage", "shard": 1, "range": []int{1, 2}, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"},
			map[string]any{"seat_id": "seat_2", "role": "stage", "shard": 2, "range": []int{2, 3}, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"},
		}})
	message := func(key ed25519.PrivateKey, from, to string) runcontrol.SeatStreams {
		grant := runstream.SignGrant(runstream.PairGrant{RunID: "drun_l", Epoch: 1, Lane: "fwd", FromSeat: from, ToSeat: to,
			Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", key)
		encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_1",
			"run_id": "drun_l", "seat_id": "seat_0", "epoch": 1, "directory": directory, "grants": []any{map[string]any{"type": "pair_grant",
				"run_id": "drun_l", "epoch": 1, "lane": "fwd", "from_seat": from, "to_seat": to, "carrier": "circuit", "not_after": grant.NotAfter,
				"engine_key_id": "engine_k", "signature": grant.Signature}}})
		value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
		if err != nil {
			t.Fatal(err)
		}
		return *value.(*runcontrol.SeatStreams)
	}
	_, stranger, _ := ed25519.GenerateKey(rand.Reader)
	staged := filepath.Join(workspace, "directory", "1.json")
	for name, refused := range map[string]runcontrol.SeatStreams{
		"another key's grant":                message(stranger, "seat_0", "seat_1"),
		"a pair the pair rule does not give": message(engine, "seat_0", "seat_2"),
	} {
		err := lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_0", Streams: refused})
		if err == nil || !strings.Contains(err.Error(), "grant") {
			t.Fatalf("%s: applied (%v)", name, err)
		}
		if _, err := os.Stat(staged); err == nil {
			t.Fatalf("%s: a directory is staged", name)
		}
	}
	if err := lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_1", Streams: message(engine, "seat_0", "seat_1")}); err == nil {
		t.Fatal("another attempt's seat_streams is applied")
	}
	if err := lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_0", Streams: message(engine, "seat_0", "seat_1"),
		Peers: map[string]runseat.LanePeer{"seat_1": {NodeID: "node_other", LaneKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("the directory is not staged: %v", err)
	}

	for name, peer := range map[string]runseat.LanePeer{"no lane key": {NodeID: "node_foreign"}, "a malformed lane key": {NodeID: "node_foreign", LaneKey: "not a key"}} {
		if err := lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_0", Streams: message(engine, "seat_0", "seat_1"),
			Peers: map[string]runseat.LanePeer{"seat_1": peer}}); err == nil {
			t.Fatalf("%s: applied", name)
		}
	}
	state, err := lanes.DetachLanes(ctx, runseat.LaneSeat{RunID: "drun_l", SeatID: "seat_0", AttemptID: "att_0"})
	if err != nil || len(state.Receipts) != 0 {
		t.Fatalf("detach: %+v %v", state, err)
	}
	if _, err := os.Stat(runseat.LaneSocketPath(workspace)); err == nil {
		t.Fatal("the socket outlives its seat")
	}
	if len(lanes.runs) != 0 {
		t.Fatal("the run's lanes outlive its last seat")
	}
}
