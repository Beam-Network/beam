package runs

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func stepTask(seq int64, invocation, step string) runseat.Event {
	event := taskEvent(seq, invocation)
	event.TaskResult.StepRef.StepID = step
	return event
}

func dueReports(run *RunConnector, steps ...string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	for _, batch := range run.reports {
		if len(steps) == 0 || slices.Contains(steps, batch.step.StepID) {
			batch.since = time.Time{}
		}
	}
}

func dueReceipts(run *RunConnector) {
	run.mu.Lock()
	defer run.mu.Unlock()
	for _, batch := range run.receiptBatches {
		batch.since = time.Time{}
	}
}

func (p *restartPlane) crashAfterFirstEntry(run *RunConnector, flush func(), check func()) {
	p.t.Helper()
	var written []byte
	run.entryQueued = func() {
		if written != nil {
			return
		}
		run.persist()
		if check != nil {
			check()
		}
		var err error
		if written, err = os.ReadFile(p.state); err != nil {
			p.t.Fatal(err)
		}
	}
	flush()
	run.entryQueued = nil
	if written == nil {
		p.t.Fatal("no entry joined the outbox")
	}
	if err := os.WriteFile(p.state, written, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *restartPlane) entriesOf(kind string) int {
	count := 0
	for _, item := range p.relayedItems() {
		body, _ := base64.StdEncoding.DecodeString(item.BodyBase64)
		if entry, err := runcontrol.DecodeEntry(body); err == nil && entry.Kind == kind {
			count++
		}
	}
	return count
}

func (p *restartPlane) laneKeys(run *RunConnector) map[string]ed25519.PrivateKey {
	run.mu.Lock()
	defer run.mu.Unlock()
	private, public := map[string]ed25519.PrivateKey{}, map[string]ed25519.PublicKey{}
	for _, seatID := range []string{"seat_0", "seat_1"} {
		key := run.laneKey(restartRun, run.seats[runSeatKey(restartRun, seatID)].workerID)
		private[seatID], public[seatID] = key, key.Public().(ed25519.PublicKey)
	}
	run.laneKeys[restartRun] = public
	return private
}

func laneReceipts(seq int64, keys map[string]ed25519.PrivateKey) runseat.Event {
	receipt := runstream.Receipt{Lane: "feed", FromSeat: "seat_0", ToSeat: "seat_1", StreamID: strings.Repeat("ab", 16), Seq: [2]uint64{1, 4},
		Frames: 4, Bytes: 4096, Units: 4, ChainHead: strings.Repeat("c", 64)}
	receipt.SigSender = runstream.SignReceipt(restartRun, receipt, keys["seat_0"])
	countersigned := runstream.SignReceipt(restartRun, receipt, keys["seat_1"])
	receipt.SigReceiver = &countersigned
	return runseat.Event{Seq: seq, Kind: runseat.EventStreamReceipts, At: timestamp(time.Now()),
		StreamReceipts: &runseat.StreamReceiptsEvent{Round: 1, Receipts: []runseat.BookedReceipt{{Receipt: receipt, Out: true}}}}
}

func TestWriteAtAReportsEntryHasItsSignedPastKeys(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	plane.start(old)
	plane.report(old, "seat_1", stepTask(1, "inv_x", "s2"))
	plane.report(old, "seat_0", stepTask(1, "inv_a", "s1"), stepTask(2, "inv_b", "s2"))

	dueReports(old, "s2")
	plane.crashAfterFirstEntry(old, old.flushReports, nil)

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())
	plane.report(fresh, "seat_0", stepTask(1, "inv_a", "s1"), stepTask(2, "inv_b", "s2"))
	dueReports(fresh)
	fresh.relayTick(t.Context())
	fresh.relayTick(t.Context())
	if counts := plane.mentions("inv_a", "inv_b", "inv_x"); counts["inv_a"] != 1 || counts["inv_b"] != 1 || counts["inv_x"] != 1 {
		t.Fatalf("reported in the log: %v, want each invocation once", counts)
	}
}

func TestWriteAtAReceiptsEntryHasItsSignedPastKeys(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	plane.start(old)
	keys := plane.laneKeys(old)

	plane.report(old, "seat_0", stepTask(1, "inv_a", "s1"), laneReceipts(2, keys))
	dueReceipts(old)
	plane.crashAfterFirstEntry(old, func() { old.flushStreamReceipts(t.Context()) }, nil)

	fresh := plane.connector()

	plane.laneKeys(fresh)
	fresh.closeOrphans(t.Context())
	plane.report(fresh, "seat_0", stepTask(1, "inv_a", "s1"), laneReceipts(2, keys))
	dueReports(fresh)
	dueReceipts(fresh)
	fresh.relayTick(t.Context())
	fresh.relayTick(t.Context())
	if receipts, mentions := plane.entriesOf(runcontrol.EntryStreamReceipts), plane.mentions("inv_a"); receipts != 1 || mentions["inv_a"] != 1 {
		t.Fatalf("relayed %d stream.receipts entries and inv_a %d times, want each once", receipts, mentions["inv_a"])
	}
}

func TestWriteDuringAFlushHoldsBackTheReportsNotSigned(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	plane.start(old)
	plane.report(old, "seat_0", stepTask(1, "inv_a", "s1"))
	plane.report(old, "seat_1", stepTask(1, "inv_b", "s2"))
	dueReports(old)
	plane.crashAfterFirstEntry(old, old.flushReports, func() {
		old.mu.Lock()
		defer old.mu.Unlock()
		unsigned := 0
		for _, seatID := range []string{"seat_0", "seat_1"} {
			key := runSeatKey(restartRun, seatID)
			if slices.ContainsFunc(old.outbox[restartRun], func(entry *runEntry) bool { return entry.seatKey == key }) {
				continue
			}
			unsigned++
			if through := old.ackThroughLocked(old.seats[key]); through != 0 {
				t.Errorf("%s: its event 1 acknowledged (through %d) before its report has an entry", seatID, through)
			}
		}
		if unsigned != 1 {
			t.Errorf("%d seats without an entry at the write, want 1", unsigned)
		}
	})

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())
	plane.report(fresh, "seat_0", stepTask(1, "inv_a", "s1"))
	plane.report(fresh, "seat_1", stepTask(1, "inv_b", "s2"))
	dueReports(fresh)
	fresh.relayTick(t.Context())
	fresh.relayTick(t.Context())
	if counts := plane.mentions("inv_a", "inv_b"); counts["inv_a"] != 1 || counts["inv_b"] != 1 {
		t.Fatalf("reported in the log: %v, want each invocation once", counts)
	}
}

func TestPanicDuringAFlushLeavesTheReportsQueued(t *testing.T) {
	output := captureLog(t)
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	plane.report(run, "seat_0", stepTask(1, "inv_a", "s1"))
	plane.report(run, "seat_1", stepTask(1, "inv_b", "s2"))
	dueReports(run)
	panicked := false
	run.entryQueued = func() {
		if !panicked {
			panicked = true
			panic("signing broke")
		}
	}
	run.relayTick(t.Context())
	run.entryQueued = nil
	if !panicked || !strings.Contains(output.String(), "signing broke") {
		t.Fatalf("the flush did not panic as planned: %s", output.String())
	}
	run.persist()
	run.mu.Lock()
	var queued []string
	for _, batch := range run.reports {
		for _, report := range batch.reports {
			queued = append(queued, report.seat.seatID)
			if through := run.ackThroughLocked(run.seats[runSeatKey(restartRun, report.seat.seatID)]); through != 0 {
				t.Errorf("%s: its event 1 acknowledged (through %d) with its report still queued", report.seat.seatID, through)
			}
		}
	}
	run.mu.Unlock()
	if len(queued) != 1 {
		t.Fatalf("queued after the panic: %v, want the report not signed", queued)
	}
	run.relayTick(t.Context())
	run.relayTick(t.Context())
	if counts := plane.mentions("inv_a", "inv_b"); counts["inv_a"] != 1 || counts["inv_b"] != 1 {
		t.Fatalf("reported in the log: %v, want each invocation once", counts)
	}
}
