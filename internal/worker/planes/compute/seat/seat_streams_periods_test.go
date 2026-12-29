package seat

import (
	"encoding/json"
	"testing"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestReceiptPeriodsGroupAscending(t *testing.T) {
	booked := func(first uint64, period uint64) runseat.BookedReceipt {
		return runseat.BookedReceipt{Receipt: runstream.Receipt{Seq: [2]uint64{first, first}, Period: period}, Out: true}
	}
	groups := receiptPeriods([]runseat.BookedReceipt{booked(1, 1794564060), booked(2, 1794564000), booked(3, 1794564060), booked(4, 1794564120)})
	if len(groups) != 3 || groups[0].period != 1794564000 || groups[1].period != 1794564060 || groups[2].period != 1794564120 {
		t.Fatalf("groups %+v", groups)
	}
	if len(groups[1].receipts) != 2 || groups[1].receipts[0].Receipt.Seq[0] != 1 || groups[1].receipts[1].Receipt.Seq[0] != 3 {
		t.Fatalf("the second period's receipts %+v", groups[1].receipts)
	}
	if len(receiptPeriods(nil)) != 0 {
		t.Fatal("no receipt, no report")
	}
}

func TestServingEnds(t *testing.T) {
	for _, test := range []struct {
		frame map[string]any
		want  bool
	}{
		{map[string]any{"type": "step.closed", "phase": "round", "round": 1, "step_id": "serve", "outcome": "skipped"}, true},
		{map[string]any{"type": "step.closed", "phase": "before", "round": 0, "step_id": "warm", "outcome": "completed"}, false},
		{map[string]any{"type": "control", "kind": "stop"}, true},
		{map[string]any{"type": "control", "kind": "pause"}, false},
		{map[string]any{"type": "step.open", "phase": "round"}, false},
	} {
		frame, _ := json.Marshal(test.frame)
		if got := servingEnds(frame); got != test.want {
			t.Fatalf("%s: %v", frame, got)
		}
	}
}
