package seat

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func TestSeatHostReleasesLiveProgress(t *testing.T) {
	host := &seatHost{directory: t.TempDir(), status: seatBusy}
	var reports []map[string]string
	ctx := workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) { reports = append(reports, outputs) })
	live := func() *runseat.LiveProgress {
		t.Helper()
		if len(reports) == 0 {
			t.Fatal("no report")
		}
		encoded, ok := reports[len(reports)-1][runseat.ProgressLive]
		if !ok {
			return nil
		}
		var value runseat.LiveProgress
		if err := json.Unmarshal([]byte(encoded), &value); err != nil {
			t.Fatal(err)
		}
		return &value
	}
	total := int64(300)

	host.setRunning(&runningInvocation{InvocationID: "inv_1"})
	host.noteProgress("inv_other", computehost.ProgressReport{Metrics: map[string]float64{"loss": 9}})
	host.noteProgress("inv_1", computehost.ProgressReport{Steps: &runcontrol.ProgressCount{Done: 1, Total: &total},
		Metrics: map[string]float64{"loss": 0.9}, Sample: &runcontrol.ProgressSample{Step: 0, Text: "first"}})
	host.report(ctx, false)
	first := live()
	if first == nil || first.Seq != 1 || first.InvocationID != "inv_1" || first.Steps.Done != 1 || first.Metrics["loss"] != 0.9 || first.Sample.Text != "first" {
		t.Fatalf("first release = %+v", first)
	}

	host.noteProgress("inv_1", computehost.ProgressReport{Steps: &runcontrol.ProgressCount{Done: 2, Total: &total}})
	reports = nil
	host.report(ctx, false)
	if len(reports) != 0 {
		t.Fatalf("reported within the interval: %v", reports)
	}
	host.report(ctx, true)
	if again := live(); again == nil || again.Seq != 1 || again.Steps.Done != 1 {
		t.Fatalf("forced report = %+v, want the first release again", again)
	}

	host.mu.Lock()
	host.live.releasedAt = time.Now().Add(-seatLiveProgressInterval)
	host.mu.Unlock()
	host.report(ctx, false)
	second := live()
	if second == nil || second.Seq != 2 || second.Steps.Done != 2 || second.Metrics["loss"] != 0.9 || second.Sample.Text != "first" {
		t.Fatalf("second release = %+v", second)
	}

	host.setRunning(nil)
	host.noteProgress("inv_1", computehost.ProgressReport{Metrics: map[string]float64{"loss": 0.1}})
	host.report(ctx, true)
	if ended := live(); ended != nil {
		t.Fatalf("live progress after the invocation ended: %+v", ended)
	}

	host.setRunning(&runningInvocation{InvocationID: "inv_2"})
	host.noteProgress("inv_2", computehost.ProgressReport{Metrics: map[string]float64{"loss": 0.4}})
	host.mu.Lock()
	host.live.releasedAt = time.Time{}
	host.mu.Unlock()
	host.report(ctx, false)
	next := live()
	if next == nil || next.Seq != 3 || next.InvocationID != "inv_2" || next.Steps != nil || next.Sample != nil || next.Metrics["loss"] != 0.4 {
		t.Fatalf("next invocation's release = %+v", next)
	}
}
