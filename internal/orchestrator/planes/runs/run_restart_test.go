package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const restartRun = "drun_restart"

type restartPlane struct {
	t         *testing.T
	workers   *registry.Registry
	tasks     *dispatch.Service
	transport *relayTransport
	key       ed25519.PrivateKey
	state     string

	mu      sync.Mutex
	relayed []runcontrol.AppendItem
}

func newRestartPlane(t *testing.T) *restartPlane {
	t.Helper()
	now := time.Now().UTC()
	workers := streamWorkers(t, now, map[string][]string{"w1": {runseat.Capability}, "w2": {runseat.Capability}})
	transport := &relayTransport{}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, transport, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	return &restartPlane{t: t, workers: workers, tasks: tasks, transport: transport, key: key,
		state: filepath.Join(t.TempDir(), "run-plane.json")}
}

func (p *restartPlane) connector() *RunConnector {
	p.t.Helper()
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		p.tasks, p.workers, gateCircuits{}, p.key)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := run.OpenState(p.state); err != nil {
		p.t.Fatal(err)
	}
	run.requester = p.answer
	p.tasks.RegisterSink(dispatch.SourceRun, run)
	return run
}

func (p *restartPlane) answer(_ context.Context, messageType string, message any) (any, error) {
	accepted := runcontrol.AckHeader{Type: messageType + "_ack", Accepted: true}
	switch typed := message.(type) {
	case runcontrol.SeatProvisioned:
		return &runcontrol.SeatProvisionedAck{AckHeader: accepted}, nil
	case runcontrol.LogRelay:
		p.mu.Lock()
		defer p.mu.Unlock()
		results := []runcontrol.RelayResult{}
		for _, item := range typed.Entries {
			p.relayed = append(p.relayed, item)
			results = append(results, runcontrol.RelayResult{BodyHash: item.BodyHash, Appended: true})
		}
		return &runcontrol.LogRelayAck{AckHeader: accepted, Results: results}, nil
	case runcontrol.SeatHeartbeat:
		return &runcontrol.SeatHeartbeatAck{Accepted: true}, nil
	}
	return &runcontrol.RunKeyRegisterAck{AckHeader: accepted}, nil
}

func (p *restartPlane) relayedItems() []runcontrol.AppendItem {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.relayed)
}

func restartOffer() *runcontrol.SeatOffer {
	return &runcontrol.SeatOffer{Header: runcontrol.Header{Type: "seat_offer", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "msg_offer_r"},
		RunID: restartRun, OfferID: "offer_r", GroupID: "group_r", Role: "train", Lifetime: "session", Runtime: "oci", TrustLevel: "verified",
		Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 64 << 20, ScratchBytes: 64 << 20},
		Slots:     []runcontrol.OfferSlot{{Slot: "train", Package: "@beam/restart", Version: "1.0.0", ArtifactSHA256: strings.Repeat("a", 64)}},
		Seats: []runcontrol.OfferSeat{{SeatID: "seat_0", ExecutionID: "exe_0", AttemptID: "att_0", Attempt: 1, Rank: 0},
			{SeatID: "seat_1", ExecutionID: "exe_1", AttemptID: "att_1", Attempt: 1, Rank: 1}},
		OfferExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
}

func (p *restartPlane) start(run *RunConnector) map[string]string {
	p.t.Helper()
	return p.startOffer(run, restartOffer())
}

func (p *restartPlane) startOffer(run *RunConnector, offer *runcontrol.SeatOffer) map[string]string {
	p.t.Helper()
	seats, err := run.provisionSeats(offer, time.Now().Add(time.Minute))
	if err != nil {
		p.t.Fatal(err)
	}
	run.seatProvisioned(offer, seats)
	placement := map[string]string{}
	for _, seat := range seats {
		slot := offer.Slots[0]
		start := &runcontrol.SeatStart{SeatID: seat.seatID, Role: offer.Role, Lifetime: "session", Backend: "external-workers",
			Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: seat.attemptID}, KeyID: run.keyID,
			PlanHash: strings.Repeat("e", 64), Epoch: 3,
			Slots: []runcontrol.SeatSlot{{Slot: slot.Slot, Package: slot.Package, Version: slot.Version, ArtifactSHA256: slot.ArtifactSHA256,
				Descriptor: runcontrol.SeatRunDescriptor{Sandbox: contracts.ActionSandbox{Runtime: "oci"}}}},
			Resources: offer.Resources, LeaseExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339Nano)}
		start.RunID = restartRun
		if ack := run.handleSeatStart(p.t.Context(), start); !ack.Accepted {
			p.t.Fatalf("seat_start of %s refused: %+v", seat.seatID, ack.Error)
		}
		placement[seat.seatID] = seat.workerID
	}
	return placement
}

func (p *restartPlane) report(run *RunConnector, seatID string, events ...runseat.Event) {
	p.t.Helper()
	run.mu.Lock()
	seat := *run.seats[runSeatKey(restartRun, seatID)]
	run.mu.Unlock()
	encoded, _ := json.Marshal(events)
	if err := p.tasks.HandleProgress(seat.workerID, domain.Progress{WorkloadID: seat.executionID, AttemptID: seat.attemptID,
		Outputs: map[string]string{runseat.ProgressStatus: "ready", runseat.ProgressInbox: "0", runseat.ProgressEvents: string(encoded)}}); err != nil {
		p.t.Fatal(err)
	}
}

func readyEvent(seq int64) runseat.Event {
	protocol := runcontrol.MemberRunProtocol
	return runseat.Event{Seq: seq, Kind: runseat.EventReady, At: timestamp(time.Now()), Ready: &runseat.Ready{Protocol: &protocol, Installed: map[string]int64{}}}
}

func metricEvent(seq int64) runseat.Event {
	frame, _ := json.Marshal(map[string]any{"type": runcontrol.FrameMetrics, "metrics": map[string]float64{"loss": 0.5}})
	return runseat.Event{Seq: seq, Kind: runseat.EventFrame, At: timestamp(time.Now()), Frame: &runseat.FrameEvent{Frame: frame}}
}

func (p *restartPlane) cancelled() []string {
	p.transport.mu.Lock()
	defer p.transport.mu.Unlock()
	return slices.Clone(p.transport.cancelled)
}

func TestRebuiltRunPlaneAdoptsLiveSeats(t *testing.T) {
	plane := newRestartPlane(t)
	old := plane.connector()
	placement := plane.start(old)
	plane.report(old, "seat_0", readyEvent(1))
	plane.report(old, "seat_1", readyEvent(1), metricEvent(2))
	old.persist()
	old.mu.Lock()
	var signed []runcontrol.AppendItem
	for _, entry := range old.outbox[restartRun] {
		signed = append(signed, entry.item)
	}
	old.mu.Unlock()
	if len(signed) != 3 {
		t.Fatalf("the old plane signed %d entries, want 3", len(signed))
	}

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())
	if cancelled := plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("the rebuilt plane cancelled %v", cancelled)
	}
	fresh.mu.Lock()
	for seatID, workerID := range placement {
		seat := fresh.seats[runSeatKey(restartRun, seatID)]
		switch {
		case seat == nil:
			t.Errorf("seat %s not adopted", seatID)
		case seat.workerID != workerID || seat.workloadKey == "" || seat.start == nil || seat.groupID != "group_r" || seat.offerID != "offer_r":
			t.Errorf("seat %s adopted as %+v", seatID, seat)
		case seat.start.PlanHash != strings.Repeat("e", 64) || seat.start.Holder.Hotkey != "hotkey":
			t.Errorf("seat %s adopted with start %+v", seatID, seat.start)
		}
	}
	if seat := fresh.seats[runSeatKey(restartRun, "seat_1")]; seat == nil || seat.rank != 1 || seat.handled != 2 {
		t.Errorf("seat_1 adopted as %+v, want rank 1 and its 2 events handled", seat)
	}
	fresh.mu.Unlock()
	if held := fresh.HeldWorkers(); len(held) != 2 {
		t.Fatalf("the rebuilt plane holds %v, want both Workers", held)
	}

	fresh.relayTick(t.Context())
	fresh.relayTick(t.Context())
	relayed := plane.relayedItems()
	if !slices.Equal(relayed, signed) {
		t.Fatalf("relayed %d entries after the rebuild, want the %d the old plane signed, once, with their signatures", len(relayed), len(signed))
	}

	plane.report(fresh, "seat_1", readyEvent(1), metricEvent(2))
	fresh.relayTick(t.Context())
	if relayed := plane.relayedItems(); len(relayed) != len(signed) {
		t.Fatalf("%d entries relayed once the events came again, want %d", len(relayed), len(signed))
	}
	if cancelled := plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("cancelled %v", cancelled)
	}
}

func TestEventsAcknowledgedOnceWritten(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	plane.report(run, "seat_0", readyEvent(1))
	run.mu.Lock()
	seat := run.seats[runSeatKey(restartRun, "seat_0")]
	before := run.ackThroughLocked(seat)
	run.mu.Unlock()
	run.persist()
	run.mu.Lock()
	after := run.ackThroughLocked(seat)
	run.mu.Unlock()
	if before != 0 || after != 1 {
		t.Fatalf("acknowledgeable through %d before the write and %d after, want 0 and 1", before, after)
	}
}

func TestAdoptedSeatWithoutWorkerReportIsCancelled(t *testing.T) {
	grace := runAdoptGrace
	runAdoptGrace = 50 * time.Millisecond
	t.Cleanup(func() { runAdoptGrace = grace })
	plane := newRestartPlane(t)
	old := plane.connector()
	placement := plane.start(old)
	old.persist()

	fresh := plane.connector()
	fresh.closeOrphans(t.Context())
	plane.report(fresh, "seat_0", readyEvent(1))
	time.Sleep(2 * runAdoptGrace)
	fresh.housekeeping(t.Context())
	cancelled := plane.cancelled()
	if len(cancelled) != 1 || cancelled[0] != "exe_1" {
		t.Fatalf("cancelled %v, want the seat whose Worker %s no longer reports it (exe_1)", cancelled, placement["seat_1"])
	}
}

func TestSeatHandlerPanicIsContained(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	run.persist()
	var reports []PlanePanic
	var reportsMu sync.Mutex
	run.OnPanic(func(report PlanePanic) {
		reportsMu.Lock()
		reports = append(reports, report)
		reportsMu.Unlock()
	})

	run.mu.Lock()
	broken := run.seats[runSeatKey(restartRun, "seat_0")]
	broken.lifetime, broken.invocations = "task", nil
	run.mu.Unlock()
	invoke := &runcontrol.TaskInvoke{SeatID: "seat_0", InvocationID: "inv_1", Slot: "train",
		Self: runcontrol.Endpoint{Hotkey: "hotkey"}, LeaseExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
	invoke.RunID = restartRun
	func() {
		defer run.contain("task_invoke")
		run.handleTaskInvoke(t.Context(), invoke)
	}()
	locked := make(chan struct{})
	go func() {
		run.mu.Lock()
		run.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("the panic left the state lock held")
	}
	reportsMu.Lock()
	got := slices.Clone(reports)
	reportsMu.Unlock()
	if len(got) != 1 || got[0].Where != "task_invoke" || !got[0].Rebuild || !run.NeedsRebuild() {
		t.Fatalf("reported %+v (needs rebuild %t), want one task_invoke panic needing a rebuild", got, run.NeedsRebuild())
	}
	if err := run.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	run.closeOrphans(t.Context())
	run.mu.Lock()
	adopted := run.seats[runSeatKey(restartRun, "seat_0")]
	run.mu.Unlock()
	if run.NeedsRebuild() || adopted == nil || adopted == broken || adopted.invocations == nil {
		t.Fatalf("after the rebuild: needs rebuild %t, seat %+v", run.NeedsRebuild(), adopted)
	}
	if cancelled := plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("the rebuild cancelled %v", cancelled)
	}
}

func TestPanicUnderDeferredUnlockNeedsRebuild(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	var reports []PlanePanic
	run.OnPanic(func(report PlanePanic) { reports = append(reports, report) })
	func() {
		defer run.contain("outside")
		panic("outside the lock")
	}()
	if len(reports) != 1 || reports[0].Rebuild || run.NeedsRebuild() {
		t.Fatalf("a panic outside the lock reported %+v (needs rebuild %t)", reports, run.NeedsRebuild())
	}
	run.mu.Lock()
	run.seats = nil
	run.mu.Unlock()
	func() {
		defer run.contain("seat_offer")
		_, _ = run.provisionSeats(restartOffer(), time.Now().Add(time.Minute))
	}()
	if !run.mu.mu.TryLock() {
		t.Fatal("the panic left the state lock held")
	}
	run.mu.mu.Unlock()
	if len(reports) != 2 || !reports[1].Rebuild || !run.NeedsRebuild() || !strings.Contains(string(reports[1].Stack), "provisionSeats") {
		t.Fatalf("a panic under a deferred Unlock reported %+v (needs rebuild %t)", reports[len(reports)-1], run.NeedsRebuild())
	}
}

func TestRunPlaneStateRoundTrip(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	plane.report(run, "seat_0", readyEvent(1))
	shard := int64(1)
	artifact := runcontrol.ArtifactDigest{SHA256: strings.Repeat("b", 64), SizeBytes: 10}
	run.mu.Lock()
	seat := run.seats[runSeatKey(restartRun, "seat_0")]
	seat.endpoints = map[string]*runcontrol.SeatEndpoint{runcontrol.ServeSessionsProtocol: {Protocol: runcontrol.ServeSessionsProtocol,
		BaseURL: "https://w1.example:443", TLSCertificateSHA256: strings.Repeat("c", 64), ExpiresAt: timestamp(time.Now())}}
	seat.runtimeAcked = map[string]bool{runcontrol.ServeSessionsProtocol: true}
	key := runSeatKey(restartRun, "seat_0")
	run.produced[key] = []workspaceProduced{{result: outputResult{invocationID: "inv_1"}, port: "model", shard: &shard, artifact: artifact}}
	run.deliveries[key] = []workspaceDelivery{{transferID: "tr_1", result: outputResult{occurrence: runcontrol.StepRef{Phase: "round", Round: 2, StepID: "train"}},
		port: "model"}}
	offer := exchangeSessionOffer{Type: contracts.RoomWorkloadOffer, WorkloadID: "xs_1", Epoch: 3, Attempt: 1}
	offer.Details.RunID, offer.Details.Hotkey, offer.Details.ExpiresAt = restartRun, "hotkey", time.Now().Add(time.Hour).UTC()
	offer.Details.Seats = []exchangeSessionSeat{{SeatID: "seat_0", AttemptID: "att_0", GroupID: "group_r"}}
	run.sessions["xs_1"] = &exchangeSession{offer: offer, workerIDs: []string{"w1"}, receipts: []runseat.Receipt{{FromSeat: "seat_1", ToSeat: "seat_0",
		SHA256: strings.Repeat("d", 64), SizeBytes: 5}}, receiptBase: 4, progressSeq: 2, files: 4, bytes: 40}
	run.exchange[restartRun] = &runExchange{circuitID: runExchangeCircuitID(restartRun), token: strings.Repeat("t", 43), peers: []string{"w1|", "w2|"}, version: 7}
	run.readDirect[restartRun] = map[string]bool{"w1": true}
	run.relayRoutes[restartRun] = map[[2]string]*relayRoute{{"seat_0", "seat_1"}: {relayID: "rl_1", seats: [2]string{"seat_0", "seat_1"},
		attempts: map[string]string{"seat_0": "att_0"}, url: "https://relay.example/v1/r/rl_1", cert: strings.Repeat("e", 64), tokens: map[string]string{"seat_0": "tok"}}}
	leg := workspaceLegOffer{Type: contracts.RoomWorkloadOffer, WorkloadID: "tr_1.read", Attempt: 2}
	leg.Details.RunID, leg.Details.TransferID, leg.Details.Direction = restartRun, "tr_1", runseat.WorkspaceRead
	run.workspaces["tr_1.read"] = &runWorkspaceLeg{offer: leg, workerIDs: []string{"w1"}, artifact: &artifact, runtimeSent: map[string]bool{"w1": true},
		relayed: map[string]int{"w1": 3}, storageRelayed: map[string]int{}, progressSeq: 1, files: 3, bytes: 30,
		parts: map[string]*runWorkspacePart{"w1": {workerID: "w1", nodeID: "node_w1", seats: []runseat.WorkspaceSeat{{SeatID: "seat_0", AttemptID: "att_0"}},
			workloadKey: "wsp_1/a2", dispatched: true}}}
	run.epochs[restartRun] = 5
	run.mu.Unlock()
	run.persist()
	written := snapshotJSON(t, run)

	restored := plane.connector()
	restored.closeOrphans(t.Context())
	if again := snapshotJSON(t, restored); again != written {
		t.Fatalf("the restored plane writes another state:\n%s\nwant\n%s", again, written)
	}
}

func snapshotJSON(t *testing.T, run *RunConnector) string {
	t.Helper()
	run.mu.Lock()
	state, _ := run.snapshotLocked(run.store)
	run.mu.Unlock()

	for index := range state.Seats {
		state.Seats[index].LeaseExpiresAt, state.Seats[index].Acked = time.Time{}, 0
	}
	encoded, err := json.MarshalIndent(state, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestSuspendResumeAndSelfRebuildKeepSeats(t *testing.T) {
	backoff := runRebuildMinBackoff
	runRebuildMinBackoff = 10 * time.Millisecond
	t.Cleanup(func() { runRebuildMinBackoff = backoff })
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	run.Suspend(t.Context())
	if !run.Suspended() {
		t.Fatal("the plane is not suspended")
	}
	if err := run.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	run.closeOrphans(t.Context())
	if run.Suspended() || len(run.HeldWorkers()) != 2 {
		t.Fatalf("after resume: suspended %t, holds %v", run.Suspended(), run.HeldWorkers())
	}
	func() {
		defer run.contain("seat_stop")
		run.mu.Lock()
		var broken map[string]bool
		broken["x"] = true
		run.mu.Unlock()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for run.NeedsRebuild() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if run.NeedsRebuild() {
		t.Fatal("the plane did not rebuild itself")
	}
	run.closeOrphans(t.Context())
	if len(run.HeldWorkers()) != 2 {
		t.Fatalf("after the rebuild the plane holds %v", run.HeldWorkers())
	}
	if cancelled := plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("cancelled %v", cancelled)
	}
}
