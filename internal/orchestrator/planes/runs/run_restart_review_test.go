package runs

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func taskEvent(seq int64, invocationID string) runseat.Event {
	return runseat.Event{Seq: seq, Kind: runseat.EventTaskResult, At: timestamp(time.Now()),
		TaskResult: &runseat.TaskResult{StepRef: runcontrol.StepRef{Phase: "round", Round: 1, StepID: "train"}, InvocationID: invocationID,
			Outputs: []runcontrol.PortArtifact{}, Metrics: map[string]float64{}}}
}

func (p *restartPlane) mentions(invocations ...string) map[string]int {
	counts := map[string]int{}
	for _, item := range p.relayedItems() {
		body, _ := base64.StdEncoding.DecodeString(item.BodyBase64)
		for _, invocation := range invocations {
			counts[invocation] += strings.Count(string(body), `"`+invocation+`"`)
		}
	}
	return counts
}

func TestReportsWaitingForTheirBatchAreReportedOnce(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	plane.start(old)
	plane.report(old, "seat_1", taskEvent(1, "inv_b"))
	plane.report(old, "seat_0", taskEvent(1, "inv_a"))
	old.persist()

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())

	plane.report(fresh, "seat_0", taskEvent(1, "inv_a"))
	plane.report(fresh, "seat_1", taskEvent(1, "inv_b"))
	time.Sleep(runReportWindow + 200*time.Millisecond)
	fresh.relayTick(t.Context())
	fresh.relayTick(t.Context())
	if counts := plane.mentions("inv_a", "inv_b"); counts["inv_a"] != 1 || counts["inv_b"] != 1 {
		t.Fatalf("reported in the log: %v, want each invocation once", counts)
	}
}

func TestAdoptionKeepsTheCurrentAttempt(t *testing.T) {
	plane := newRestartPlane(t)
	plane.workers = streamWorkers(t, time.Now().UTC(), map[string][]string{"w1": {runseat.Capability}, "w2": {runseat.Capability}, "w3": {runseat.Capability}})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, plane.workers, plane.transport, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	plane.tasks = tasks
	old := plane.connector()
	plane.start(old)

	offer := restartOffer()
	offer.OfferID, offer.MessageID = "offer_r2", "msg_offer_r2"
	offer.Seats = []runcontrol.OfferSeat{{SeatID: "seat_0", ExecutionID: "exe_0b", AttemptID: "att_0b", Attempt: 2, Rank: 0}}
	plane.startOffer(old, offer)
	old.persist()

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())
	fresh.mu.Lock()
	held := fresh.seats[runSeatKey(restartRun, "seat_0")]
	fresh.mu.Unlock()
	if held == nil || held.attemptID != "att_0b" || held.offerID != "offer_r2" {
		t.Fatalf("seat_0 adopted as %+v, want attempt att_0b of offer_r2", held)
	}
	if cancelled := plane.cancelled(); len(cancelled) != 1 || cancelled[0] != "exe_0" {
		t.Fatalf("cancelled %v, want the stale attempt exe_0 only", cancelled)
	}
}

func TestEventsAcknowledgedAfterTheWrite(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	plane.report(run, "seat_0", readyEvent(1))
	run.relayTick(t.Context())
	deadline := time.Now().Add(5 * time.Second)
	for {
		plane.transport.mu.Lock()
		acked := false
		for _, spec := range plane.transport.offered {
			var signal runseat.Signal
			if spec.Kind == domain.KindRunSignal && json.Unmarshal(spec.Payload, &signal) == nil && signal.SeatID == "seat_0" && signal.AckThrough == 1 {
				acked = true
			}
		}
		plane.transport.mu.Unlock()
		if acked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("event 1 of seat_0 not acknowledged after the write")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUnwritableStoreDegrades(t *testing.T) {
	plane := newRestartPlane(t)
	plane.state = filepath.Join(t.TempDir(), "state", "run-plane.json")
	run := plane.connector()
	plane.start(run)
	directory := filepath.Dir(plane.state)
	if err := os.Chmod(directory, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })
	plane.report(run, "seat_0", readyEvent(1))
	for range runStoreFailureLimit {
		run.relayTick(t.Context())
	}
	if run.writesAhead() || len(run.Warnings()) == 0 {
		t.Fatalf("after %d failed writes: writes ahead %t, warnings %v", runStoreFailureLimit, run.writesAhead(), run.Warnings())
	}
	run.relayTick(t.Context())
	if len(plane.relayedItems()) != 1 {
		t.Fatalf("relayed %d entries without the store, want the ready entry", len(plane.relayedItems()))
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	run.relayTick(t.Context())
	if !run.writesAhead() {
		t.Fatal("a store written again does not write ahead again")
	}
}

func TestUnreadableStoreIsMovedAside(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	plane.start(old)
	if err := os.WriteFile(plane.state, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := plane.connector()

	if held := fresh.HeldWorkers(); len(held) != 2 || len(fresh.ReconcileAttempts()) != 2 {
		t.Fatalf("held %v, reconciled %v, want both seats", held, fresh.ReconcileAttempts())
	}
	aside, _ := filepath.Glob(plane.state + ".unreadable-*")
	if len(aside) != 1 {
		t.Fatalf("moved aside: %v", aside)
	}
	if err := os.WriteFile(plane.state, []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh.life.rebuild.Store(true)
	if err := fresh.Rebuild(t.Context()); err != nil || fresh.NeedsRebuild() || len(fresh.HeldWorkers()) != 2 {
		t.Fatalf("rebuild over an unreadable store: %v, needs rebuild %t, holds %v", err, fresh.NeedsRebuild(), fresh.HeldWorkers())
	}
	fresh.closeOrphans(t.Context())
	if cancelled := plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("cancelled %v", cancelled)
	}
}

func TestEventEntriesSignDeterministically(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	run.mu.Lock()
	seat := *run.seats[runSeatKey(restartRun, "seat_0")]
	run.mu.Unlock()
	seat.eventSeq, seat.eventAt = 7, timestamp(time.Now().Add(-time.Second))
	sign := func() runcontrol.AppendItem {
		entry := &runEntry{kind: runcontrol.EntryMetric, seat: seat, discriminator: "ev7", payload: json.RawMessage(`{"seat_id":"seat_0","round":1,"metrics":{"loss":1}}`)}
		at, _ := time.Parse(time.RFC3339Nano, seat.eventAt)
		if err := run.sign(entry, 3, at); err != nil {
			t.Fatal(err)
		}
		return entry.item
	}
	if first, second := sign(), sign(); first != second {
		t.Fatal("an entry signed twice for one event differs")
	}
}

func TestRebuildKeepsASuspension(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	run.Suspend(t.Context())
	if err := run.Rebuild(t.Context()); err != nil || !run.Suspended() {
		t.Fatalf("after a rebuild: %v, suspended %t", err, run.Suspended())
	}
	if err := run.Resume(t.Context()); err != nil || run.Suspended() || len(run.HeldWorkers()) != 2 {
		t.Fatalf("after resume: %v, suspended %t, holds %v", err, run.Suspended(), run.HeldWorkers())
	}
}

func TestReportSignedPastTheHeldEventIsNotSignedAgain(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	plane.start(old)
	at := func(seq int64, invocation, step string) runseat.Event {
		event := taskEvent(seq, invocation)
		event.TaskResult.StepRef.StepID = step
		return event
	}
	plane.report(old, "seat_1", at(1, "inv_x", "s2"))
	time.Sleep(runReportWindow + 100*time.Millisecond)
	plane.report(old, "seat_0", at(1, "inv_a", "s1"), at(2, "inv_b", "s2"))

	old.relayTick(t.Context())

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())
	plane.report(fresh, "seat_0", at(1, "inv_a", "s1"), at(2, "inv_b", "s2"))
	time.Sleep(runReportWindow + 200*time.Millisecond)
	fresh.relayTick(t.Context())
	fresh.relayTick(t.Context())
	if counts := plane.mentions("inv_a", "inv_b", "inv_x"); counts["inv_a"] != 1 || counts["inv_b"] != 1 || counts["inv_x"] != 1 {
		t.Fatalf("reported in the log: %v, want each invocation once", counts)
	}
}
