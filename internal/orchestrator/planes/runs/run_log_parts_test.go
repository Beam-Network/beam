package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

var partsLogStep = runcontrol.StepRef{Phase: "round", Round: 12, StepID: "sync-model"}

func partsLogRun(t *testing.T, seatIDs ...string) *RunConnector {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	run := &RunConnector{key: key, keyID: "rk_parts", seats: map[string]*runSeat{}, outbox: map[string][]*runEntry{}, epochs: map[string]int64{},
		reports: map[string]*runReportBatch{}}
	for _, seatID := range seatIDs {
		start := &runcontrol.SeatStart{HostHeader: runcontrol.HostHeader{RunID: "drun_parts"}, SeatID: seatID, PlanHash: strings.Repeat("e", 64), Epoch: 1,
			Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: "att_" + seatID}}
		run.seats[runSeatKey("drun_parts", seatID)] = &runSeat{runID: "drun_parts", seatID: seatID, attemptID: "att_" + seatID, start: start}
	}
	return run
}

func contribute(t *testing.T, run *RunConnector, seatID string, seq int64, artifacts []runseat.OutputArtifact) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"type": runcontrol.FrameStepResult, "phase": partsLogStep.Phase, "round": partsLogStep.Round,
		"step_id": partsLogStep.StepID, "outputs": []any{}, "metrics": map[string]any{"loss": 2.31}, "units": 2, "base_version": 11})
	if err != nil {
		t.Fatal(err)
	}
	run.handleEvent("drun_parts", seatID, runseat.Event{Seq: seq, Kind: runseat.EventFrame,
		Frame: &runseat.FrameEvent{Frame: frame, Duty: "contribute", Artifacts: artifacts, Round: partsLogStep.Round}})
}

func signQueued(t *testing.T, run *RunConnector) {
	t.Helper()
	if len(run.reports) != 1 {
		t.Fatalf("%d report batches queued", len(run.reports))
	}
	for _, batch := range run.reports {
		run.signReports(batch, slices.Clone(batch.reports))
	}
}

func signedEntry(t *testing.T, run *RunConnector) *runcontrol.Entry {
	t.Helper()
	entries := run.outbox["drun_parts"]
	if len(entries) != 1 {
		t.Fatalf("%d entries signed", len(entries))
	}
	body, err := base64.StdEncoding.DecodeString(entries[0].item.BodyBase64)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := runcontrol.DecodeEntry(body)
	if err != nil {
		t.Fatalf("the signed entry is refused: %v", err)
	}
	return entry
}

func partArtifacts(letters ...string) []runseat.OutputArtifact {
	var artifacts []runseat.OutputArtifact
	for index, letter := range letters {
		shard := int64(len(letters) - 1 - index)
		artifacts = append(artifacts, runseat.OutputArtifact{Port: "weights", Shard: &shard, Artifact: digestOf(letter)})
	}
	return artifacts
}

func checkParts(t *testing.T, parts []runcontrol.ShardArtifact, letters ...string) {
	t.Helper()
	if len(parts) != len(letters) {
		t.Fatalf("%d parts, want %d", len(parts), len(letters))
	}
	for index, part := range parts {
		if part.Shard != int64(index) || part.Artifact != digestOf(letters[index]) {
			t.Fatalf("part %d is shard %d of %s, want shard %d of %s", index, part.Shard, part.Artifact.SHA256[:1], index, letters[index])
		}
	}
}

func TestContributionByPartEntry(t *testing.T) {
	run := partsLogRun(t, "seat_learner_1")

	contribute(t, run, "seat_learner_1", 1, partArtifacts("c", "b", "a"))
	signQueued(t, run)
	entry := signedEntry(t, run)
	var payload runcontrol.ContributionPublished
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if entry.Kind != runcontrol.EntryContributionPublished || payload.Artifact != nil || payload.SeatID != "seat_learner_1" {
		t.Fatalf("entry %s: %+v", entry.Kind, payload)
	}
	checkParts(t, payload.Parts, "a", "b", "c")
}

func TestContributionByPartBatched(t *testing.T) {
	run := partsLogRun(t, "seat_learner_1", "seat_learner_2")
	contribute(t, run, "seat_learner_1", 1, []runseat.OutputArtifact{{Port: "weights", Artifact: digestOf("b")}})
	contribute(t, run, "seat_learner_2", 1, partArtifacts("e", "d"))
	signQueued(t, run)
	entry := signedEntry(t, run)
	var payload runcontrol.ReportsBatched
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if entry.Kind != runcontrol.EntryReportsBatched || len(payload.Items) != 2 {
		t.Fatalf("entry %s with %d items", entry.Kind, len(payload.Items))
	}
	whole, parted := payload.Items[0], payload.Items[1]
	if whole.SeatID != "seat_learner_1" || whole.Artifact == nil || *whole.Artifact != digestOf("b") || whole.Parts != nil {
		t.Fatalf("the whole contribution's item is %+v", whole)
	}
	if parted.SeatID != "seat_learner_2" || parted.Artifact != nil {
		t.Fatalf("the contribution by part's item is %+v", parted)
	}
	checkParts(t, parted.Parts, "d", "e")
}
