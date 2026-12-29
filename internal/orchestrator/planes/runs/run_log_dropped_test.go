package runs

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestContributionDroppedEntry(t *testing.T) {
	run := partsLogRun(t, "s1-chain")
	item := int64(2)
	dropped := func(seq int64) runseat.Event {
		return runseat.Event{Seq: seq, Kind: runseat.EventContributionDropped, ContributionDropped: &runcontrol.ContributionDropped{
			StepRef: partsLogStep, SeatID: "another_seat", NodeID: "r12-sync-model-m0x1", ContributionSequence: 41, Item: &item,
			Contributor: "s0-whole", Cause: "slow", Detail: "input_unavailable: pull … from seat s0-whole: " + strings.Repeat("no link ", 100)}}
	}
	run.handleEvent("drun_parts", "s1-chain", dropped(1))
	entry := signedEntry(t, run)
	var payload runcontrol.ContributionDropped
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if entry.Kind != runcontrol.EntryContributionDropped || entry.Author.Kind != "orchestrator" || entry.Author.SeatID != "s1-chain" ||
		payload.SeatID != "s1-chain" || payload.StepRef != partsLogStep || payload.NodeID != "r12-sync-model-m0x1" || payload.ContributionSequence != 41 ||
		payload.Item == nil || *payload.Item != 2 || payload.Contributor != "s0-whole" || payload.Cause != runcontrol.DropInputUnavailable ||
		!strings.HasPrefix(payload.Detail, "input_unavailable: pull") || len([]rune(payload.Detail)) > runcontrol.MaxDropDetail {
		t.Fatalf("entry %s by %+v: %+v", entry.Kind, entry.Author, payload)
	}

	first := entry.EntryID
	run.outbox = map[string][]*runEntry{}
	run.handleEvent("drun_parts", "s1-chain", dropped(2))
	if again := signedEntry(t, run); again.EntryID != first {
		t.Fatalf("the same drop got entry %s, then %s", first, again.EntryID)
	}
}
