package seat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

var partsStep = runcontrol.StepRef{Phase: "round", Round: 3, StepID: "sparseloco"}

func partsSession(t *testing.T, exchange *workerExchange) *seatSession {
	t.Helper()
	root := t.TempDir()
	host := &seatHost{seat: runseat.Seat{RunID: "drun_parts", SeatID: "seat_whole", AttemptID: "att_whole", Lifetime: "session"},
		directory: runseat.SeatDirectory(root, "att_whole"), workspace: runseat.WorkspaceDirectory(root, "att_whole"),
		inbox: runseat.InboxDirectory(root, "att_whole"), exchange: exchange, done: make(chan struct{})}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	return &seatSession{host: host, frames: make(chan []byte, 64), steps: map[runcontrol.StepRef]map[stepPart]stepRequest{},
		merges: map[mergeKey]mergeRequest{}, ready: true, cancel: func() {}}
}

func (s *seatSession) signal(t *testing.T, frame map[string]any, outputs []runcontrol.OutputDeliveries, peers []runseat.Peer) []byte {
	t.Helper()
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	s.forward(context.Background(), runcontrol.SessionSignal{Frame: encoded, Outputs: outputs}, peers)
	select {
	case line := <-s.frames:
		return line
	default:
		t.Fatalf("frame %s was not forwarded to the program", encoded)
		return nil
	}
}

func (s *seatSession) answer(t *testing.T, frame map[string]any, files map[string]string) *seatFailure {
	t.Helper()
	for path, content := range files {
		file := filepath.Join(s.host.workspace, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return s.programFrame(context.Background(), encoded)
}

func (s *seatSession) frameEvents() []runseat.FrameEvent {
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	var frames []runseat.FrameEvent
	for _, event := range s.host.state.Events {
		if event.Kind == runseat.EventFrame && event.Frame != nil {
			frames = append(frames, *event.Frame)
		}
	}
	return frames
}

func digestText(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func heldWithin(t *testing.T, host *seatHost, digest string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(host.artifacts, digest)); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("seat %s does not hold %s", host.seat.SeatID, digest)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func notHeld(t *testing.T, host *seatHost, digest string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(host.artifacts, digest)); err == nil {
		t.Fatalf("seat %s holds %s, another part's artifact", host.seat.SeatID, digest)
	}
}

func shardOf(value int64) *int64 { return &value }

func exchangeTo(seatID string) []runcontrol.Delivery {
	return []runcontrol.Delivery{{Transport: runcontrol.TransportExchange, To: []runcontrol.Endpoint{{Kind: "seat", SeatID: seatID}}}}
}

func openParts() map[string]any {
	return map[string]any{"type": runcontrol.FrameStepOpen, "phase": partsStep.Phase, "round": partsStep.Round, "step_id": partsStep.StepID,
		"slot": nil, "duty": "contribute", "inputs": []any{}, "deadline_at": nil, "config_version": 0,
		"shards": []any{map[string]any{"shard": 0, "range": []int{0, 4}}, map[string]any{"shard": 1, "range": []int{4, 8}},
			map[string]any{"shard": 2, "range": []int{8, 12}}}}
}

func partOutputs() []runcontrol.OutputDeliveries {
	return []runcontrol.OutputDeliveries{
		{Port: "weights", Shard: shardOf(0), Deliveries: exchangeTo("seat_chain_0")},
		{Port: "weights", Shard: shardOf(1), Deliveries: exchangeTo("seat_chain_1")},
		{Port: "weights", Shard: shardOf(2), Deliveries: []runcontrol.Delivery{{Transport: runcontrol.TransportTR, TransferID: "rtr_part2",
			To: []runcontrol.Endpoint{{Kind: "seat", SeatID: "seat_chain_2"}}}}},
	}
}

func partsResult(outputs ...map[string]any) map[string]any {
	list := make([]any, len(outputs))
	for index, output := range outputs {
		list[index] = output
	}
	return map[string]any{"type": runcontrol.FrameStepResult, "phase": partsStep.Phase, "round": partsStep.Round, "step_id": partsStep.StepID,
		"outputs": list, "metrics": map[string]any{"loss": 2.31}, "units": 8, "base_version": 0}
}

func partOutput(port string, shard int) map[string]any {
	return map[string]any{"port": port, "path": "outputs/r3/" + port + "-" + string(rune('0'+shard)) + ".bin", "shard": shard}
}

func partFiles(port string, shards ...int) map[string]string {
	files := map[string]string{}
	for _, shard := range shards {
		files["outputs/r3/"+port+"-"+string(rune('0'+shard))+".bin"] = strings.Repeat("part "+string(rune('0'+shard))+" of the model\n", 64)
	}
	return files
}

func TestSessionContributionByPart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exchange := newWorkerExchange()
	chain0, chain1 := exchangeTestSeat(t, "att_chain_0"), exchangeTestSeat(t, "att_chain_1")
	exchange.attach(ctx, nil, chain0)
	exchange.attach(ctx, nil, chain1)
	session := partsSession(t, exchange)
	peers := []runseat.Peer{{SeatID: "seat_chain_0", AttemptID: "att_chain_0"}, {SeatID: "seat_chain_1", AttemptID: "att_chain_1"}}
	open := openParts()
	open["object"] = "weights"

	if line := session.signal(t, open, partOutputs(), peers); !strings.Contains(string(line), `"object":"weights"`) {
		t.Fatalf("the program got %s, want the step.open naming object weights", line)
	}

	files := partFiles("weights", 0, 1, 2)
	if failure := session.answer(t, partsResult(partOutput("weights", 2), partOutput("weights", 0), partOutput("weights", 1)), files); failure != nil {
		t.Fatalf("the contribution by part was refused: %v", failure)
	}
	frames := session.frameEvents()
	if len(frames) != 1 || frames[0].Duty != "contribute" || len(frames[0].Artifacts) != 3 {
		t.Fatalf("frame events %+v", frames)
	}
	digests := map[int64]string{}
	for _, artifact := range frames[0].Artifacts {
		if artifact.Shard == nil || artifact.Port != "weights" {
			t.Fatalf("artifact %+v names no part", artifact)
		}
		want := digestText(files["outputs/r3/weights-"+string(rune('0'+*artifact.Shard))+".bin"])
		if artifact.Artifact.SHA256 != want {
			t.Fatalf("part %d is %s, want %s", *artifact.Shard, artifact.Artifact.SHA256, want)
		}
		digests[*artifact.Shard] = want
		if _, err := os.Stat(filepath.Join(session.host.artifacts, want)); err != nil {
			t.Fatalf("part %d is not held: %v", *artifact.Shard, err)
		}
	}
	heldWithin(t, chain0, digests[0])
	heldWithin(t, chain1, digests[1])
	notHeld(t, chain0, digests[1])
	notHeld(t, chain0, digests[2])
	notHeld(t, chain1, digests[0])
	notHeld(t, chain1, digests[2])
}

func TestSessionContributionByPartRefusals(t *testing.T) {
	compute := openParts()
	delete(compute, "shards")
	compute["duty"], compute["slot"] = "compute", "train"
	whole := openParts()
	delete(whole, "shards")
	wholeOutputs := []runcontrol.OutputDeliveries{{Port: "weights", Deliveries: exchangeTo("seat_chain_0")}}
	for _, test := range []struct {
		name    string
		open    map[string]any
		outputs []runcontrol.OutputDeliveries
		result  map[string]any
		files   map[string]string
	}{
		{"a part missing", openParts(), partOutputs(), partsResult(partOutput("weights", 0), partOutput("weights", 1)), partFiles("weights", 0, 1)},
		{"another port", openParts(), partOutputs(), partsResult(partOutput("grads", 0), partOutput("grads", 1), partOutput("grads", 2)), partFiles("grads", 0, 1, 2)},
		{"a part not asked for", openParts(), partOutputs(), partsResult(partOutput("weights", 0), partOutput("weights", 1), partOutput("weights", 3)), partFiles("weights", 0, 1, 3)},
		{"a shard without shards", whole, wholeOutputs, partsResult(partOutput("weights", 0)), partFiles("weights", 0)},
		{"parts without shards", whole, wholeOutputs, partsResult(partOutput("weights", 0), partOutput("weights", 1)), partFiles("weights", 0, 1)},
		{"a shard on a compute duty", compute, nil, partsResult(partOutput("weights", 0)), partFiles("weights", 0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := partsSession(t, newWorkerExchange())
			session.signal(t, test.open, test.outputs, nil)
			failure := session.answer(t, test.result, test.files)
			if failure == nil || failure.code != "program_protocol_error" {
				t.Fatalf("got %v, want program_protocol_error", failure)
			}
			if frames := session.frameEvents(); len(frames) != 0 {
				t.Fatalf("%d frame events appended for a refused result", len(frames))
			}
		})
	}
}

func TestSessionMergeNodesOfOneOccurrence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exchange := newWorkerExchange()
	parentA, parentB := exchangeTestSeat(t, "att_parent_a"), exchangeTestSeat(t, "att_parent_b")
	exchange.attach(ctx, nil, parentA)
	exchange.attach(ctx, nil, parentB)
	session := partsSession(t, exchange)
	peers := []runseat.Peer{{SeatID: "seat_parent_a", AttemptID: "att_parent_a"}, {SeatID: "seat_parent_b", AttemptID: "att_parent_b"}}
	request := func(nodeID, parent string) {
		session.signal(t, map[string]any{"type": runcontrol.FrameMergeRequest, "phase": partsStep.Phase, "round": partsStep.Round,
			"step_id": partsStep.StepID, "object": "weights", "node_id": nodeID, "base_version": 2, "closed_sequence": 41, "version": nil,
			"contributions": []any{map[string]any{"contribution_sequence": 40, "seat_id": "seat_chain_0", "path": "inputs/" + strings.Repeat("a", 64),
				"sha256": strings.Repeat("a", 64), "base_version": 2, "units": 8, "weight": 1}},
			"output_path": "outputs/" + nodeID + "/weights"}, []runcontrol.OutputDeliveries{{Port: "weights", Deliveries: exchangeTo(parent)}}, peers)
	}
	request("r3-sparseloco-m0x0", "seat_parent_a")
	request("r3-sparseloco-m0x1", "seat_parent_b")

	results := map[string]string{"r3-sparseloco-m0x0": "merge of node m0x0\n", "r3-sparseloco-m0x1": "merge of node m0x1, longer\n"}
	for _, nodeID := range []string{"r3-sparseloco-m0x1", "r3-sparseloco-m0x0"} {
		path := "outputs/" + nodeID + "/weights"
		if failure := session.answer(t, map[string]any{"type": runcontrol.FrameMergeResult, "phase": partsStep.Phase, "round": partsStep.Round,
			"step_id": partsStep.StepID, "object": "weights", "node_id": nodeID, "path": path, "metrics": map[string]any{}},
			map[string]string{path: results[nodeID]}); failure != nil {
			t.Fatalf("merge.result of %s refused: %v", nodeID, failure)
		}
	}
	frames := session.frameEvents()
	if len(frames) != 2 {
		t.Fatalf("%d frame events, want 2", len(frames))
	}
	for index, nodeID := range []string{"r3-sparseloco-m0x1", "r3-sparseloco-m0x0"} {
		if frames[index].NodeID != nodeID || len(frames[index].Artifacts) != 1 || frames[index].Artifacts[0].Artifact.SHA256 != digestText(results[nodeID]) {
			t.Fatalf("event %d is node %q with %+v, want node %s's own result", index, frames[index].NodeID, frames[index].Artifacts, nodeID)
		}
	}
	heldWithin(t, parentA, digestText(results["r3-sparseloco-m0x0"]))
	heldWithin(t, parentB, digestText(results["r3-sparseloco-m0x1"]))
	notHeld(t, parentA, digestText(results["r3-sparseloco-m0x1"]))
	notHeld(t, parentB, digestText(results["r3-sparseloco-m0x0"]))
	session.mu.Lock()
	pending := len(session.merges)
	session.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d merges still pending", pending)
	}
}
