package runs

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestRelayProgressSendsEachNewReleaseOnce(t *testing.T) {
	seat := &runSeat{runID: "drun_1", seatID: "seat_1", attemptID: "att_1"}
	var sent []runcontrol.SeatProgress
	r := &RunConnector{seats: map[string]*runSeat{runSeatKey("drun_1", "seat_1"): seat}, publisher: func(messageType string, data []byte) {
		decoded, err := runcontrol.Decode(runcontrol.BuildSubject("testnet", "orch", "hotkey", messageType), data, runcontrol.DecodeOptions{MessageType: "seat_progress"})
		if err != nil {
			t.Fatalf("seat_progress refused by the contract: %v", err)
		}
		sent = append(sent, *decoded.(*runcontrol.SeatProgress))
	}}
	total := int64(300)
	outputs := func(running string, live runseat.LiveProgress) map[string]string {
		encoded, _ := json.Marshal(live)
		return map[string]string{runseat.ProgressRunning: running, runseat.ProgressLive: string(encoded)}
	}
	release := runseat.LiveProgress{Seq: 1, InvocationID: "inv_1", Steps: &runcontrol.ProgressCount{Done: 112, Total: &total},
		Metrics: map[string]float64{"loss": 0.58, "eval_loss": 0.61}, Sample: &runcontrol.ProgressSample{Step: 100, Text: "damaged"}}

	r.relayProgress("drun_1", "seat_1", "att_1", outputs("inv_1", release))
	if len(sent) != 1 {
		t.Fatalf("sent %d, want 1", len(sent))
	}
	got := sent[0]
	if got.InvocationID != "inv_1" || got.SeatID != "seat_1" || got.RunID != "drun_1" || got.Phase != "compute" || len(got.Transfers) != 0 ||
		got.Steps.Done != 112 || *got.Steps.Total != 300 || got.Metrics["eval_loss"] != 0.61 || got.Sample.Step != 100 || got.Sample.Text != "damaged" {
		t.Fatalf("seat_progress = %+v", got)
	}

	seat.progressSentAt = time.Now().Add(-time.Minute)
	r.relayProgress("drun_1", "seat_1", "att_1", outputs("inv_1", release))
	r.relayProgress("drun_1", "seat_1", "att_2", outputs("inv_1", runseat.LiveProgress{Seq: 2, InvocationID: "inv_1", Metrics: map[string]float64{"loss": 1}}))
	r.relayProgress("drun_1", "seat_1", "att_1", outputs("", runseat.LiveProgress{Seq: 2, InvocationID: "inv_1", Metrics: map[string]float64{"loss": 1}}))
	if len(sent) != 1 {
		t.Fatalf("sent %d, want still 1", len(sent))
	}

	seat.progressSentAt = time.Now()
	next := runseat.LiveProgress{Seq: 2, InvocationID: "inv_1", Steps: &runcontrol.ProgressCount{Done: 120, Total: &total}}
	r.relayProgress("drun_1", "seat_1", "att_1", outputs("inv_1", next))
	if len(sent) != 1 {
		t.Fatalf("sent within the interval")
	}
	seat.progressSentAt = time.Now().Add(-progressRelayInterval)
	r.relayProgress("drun_1", "seat_1", "att_1", outputs("inv_1", next))
	if len(sent) != 2 || sent[1].Steps.Done != 120 || sent[1].Metrics != nil {
		t.Fatalf("sent = %+v", sent)
	}

	metrics := map[string]float64{}
	for index := range runcontrol.MaxProgressMetrics + 1 {
		metrics["m"+strconv.Itoa(index)] = 1
	}
	seat.progressSentAt = time.Time{}
	r.relayProgress("drun_1", "seat_1", "att_1", outputs("inv_1", runseat.LiveProgress{Seq: 3, InvocationID: "inv_1",
		Steps: &runcontrol.ProgressCount{Done: 400, Total: &total}, Epochs: &runcontrol.ProgressCount{Done: 1},
		Metrics: metrics, Sample: &runcontrol.ProgressSample{Step: -1, Text: "x"}}))
	if len(sent) != 3 || sent[2].Steps != nil || sent[2].Metrics != nil || sent[2].Sample != nil || sent[2].Epochs == nil || sent[2].Epochs.Done != 1 {
		t.Fatalf("sent = %+v", sent[len(sent)-1])
	}

	seat.stopReason, seat.progressSentAt = "cancelled", time.Time{}
	r.relayProgress("drun_1", "seat_1", "att_1", outputs("inv_1", runseat.LiveProgress{Seq: 4, InvocationID: "inv_1", Metrics: map[string]float64{"loss": 1}}))
	if len(sent) != 3 {
		t.Fatalf("sent for a stopping seat")
	}
}
