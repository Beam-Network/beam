package runs

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	output := &syncBuffer{}
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(output)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })
	return output
}

func TestWithdrawnRunsPlaneAdvertisesNoRunFeature(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	both := []string{runseat.Capability, runseat.StreamsCapability}
	workers := streamWorkers(t, now, map[string][]string{"worker_a": both})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}}
	action, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)
	features := action.RunFeatures()
	if !slices.Contains(features, runseat.Capability) || !slices.Contains(features, actionrun.WorkerFeatureRunStreams) ||
		!slices.Contains(features, actionrun.FeatureRunSeatShared) {
		t.Fatalf("ready features %v", features)
	}
	drain := func() bool {
		select {
		case <-action.changes:
			return true
		default:
			return false
		}
	}
	drain()

	action.SetRunsAvailable(false)
	if action.RunsAvailable() || !drain() {
		t.Fatal("withdrawing the runs plane did not ask for a capability report")
	}
	action.SetRunsAvailable(false)
	if drain() {
		t.Fatal("a withdrawal that changed nothing asked for a report")
	}
	withdrawn := action.withdrawnCapability(now, true)
	if _, err := actionrun.Encode(withdrawn); err != nil {
		t.Fatalf("withdrawn capability contract: %v", err)
	}
	if !slices.Equal(withdrawn.Features, []string{runseat.Capability, "action.exchange"}) || len(withdrawn.Workers) != 0 ||
		withdrawn.Capacity != nil || withdrawn.Sequence != now.UnixMilli() {
		t.Fatalf("withdrawn capability %+v", withdrawn)
	}
	if alone := action.withdrawnCapability(now, false); !slices.Equal(alone.Features, []string{runseat.Capability}) {
		t.Fatalf("withdrawn capability for an AR that cannot read the links: %v", alone.Features)
	}
	action.SetRunsAvailable(true)
	if !action.RunsAvailable() || !drain() {
		t.Fatal("opening the runs plane again did not ask for a capability report")
	}
}

func TestWithdrawnRunsPlaneRefusesOffersNoCapacity(t *testing.T) {
	output := captureLog(t)
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	both := []string{runseat.Capability, runseat.StreamsCapability}
	workers := streamWorkers(t, now, map[string][]string{"worker_a": both, "worker_b": both})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	offer := func(id string) *runcontrol.SeatOffer {
		return &runcontrol.SeatOffer{RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "stage", Lifetime: "session",
			Runtime: "oci", TrustLevel: "verified", Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 1 << 28, ScratchBytes: 1 << 28},
			OfferExpiresAt: now.Add(time.Minute).Format(time.RFC3339Nano),
			Seats:          []runcontrol.OfferSeat{{SeatID: "seat_" + id, ExecutionID: "exe_" + id, AttemptID: "att_" + id, Attempt: 1}}}
	}
	seats := func() int {
		run.mu.Lock()
		defer run.mu.Unlock()
		return len(run.seats)
	}
	ctx := context.Background()

	placed := offer("placed")
	run.takeSeatOffer(ctx, placed)
	if seats() != 1 {
		t.Fatalf("%d seats provisioned while open, want 1", seats())
	}

	run.setWithdrawn(true)
	run.takeSeatOffer(ctx, offer("refused"))
	if seats() != 1 {
		t.Fatal("a withdrawn runs plane provisioned a seat")
	}
	if line := "reject seat offer offer_refused of run drun_refused: no_capacity: " + withdrawnDetail; !strings.Contains(output.String(), line) {
		t.Fatalf("log %q lacks %q", output.String(), line)
	}
	if strings.Contains(output.String(), "policy_refused") {
		t.Fatal("a withdrawn runs plane refused an offer policy_refused")
	}

	run.takeSeatOffer(ctx, placed)
	if strings.Contains(output.String(), "offer_placed of run drun_placed: no_capacity") {
		t.Fatal("a redelivered offer already provisioned was refused")
	}
	run.takeRelayOffer(ctx, &runcontrol.RelayOffer{RunID: "drun_refused", RelayID: "rl_1"})
	if line := "refuse relay rl_1 of run drun_refused: no_capacity: " + withdrawnDetail; !strings.Contains(output.String(), line) {
		t.Fatalf("log %q lacks %q", output.String(), line)
	}

	run.mu.Lock()
	run.relays["rl_held"] = &runRelay{runID: "drun_placed", relayID: "rl_held", workerID: "worker_a"}
	run.mu.Unlock()
	run.takeRelayOffer(ctx, relayOffer("rl_held"))
	if strings.Contains(output.String(), "refuse relay rl_held") {
		t.Fatalf("a relay already held was refused: %s", output.String())
	}

	run.setWithdrawn(false)
	run.takeSeatOffer(ctx, offer("again"))
	if seats() != 2 {
		t.Fatalf("%d seats after the plane opened again, want 2", seats())
	}
}

func TestWithdrawnCapabilityKeepsTheCircuitFeatures(t *testing.T) {
	now := time.Now()
	a, run := reachabilityConnectors(t, now)
	crossCapable(t, run, now)
	ready := a.capabilityReport(now).Features
	run.setWithdrawn(true)
	withdrawn := a.withdrawnCapability(now, true)
	for _, feature := range []string{actionrun.FeatureRunCircuitReverse, actionrun.FeatureRunCircuitRelay, actionrun.FeatureRunCircuitCross} {
		if slices.Contains(ready, feature) != slices.Contains(withdrawn.Features, feature) {
			t.Fatalf("%s: ready %v, withdrawn %v", feature, ready, withdrawn.Features)
		}
	}
	if !slices.Contains(withdrawn.Features, actionrun.FeatureRunCircuitReverse) || !slices.Contains(withdrawn.Features, actionrun.WorkerFeatureRunStreams) {
		t.Fatalf("withdrawn features %v, want the circuit features with run.streams", withdrawn.Features)
	}
	for _, capacity := range []string{actionrun.FeatureRunSeatShared, actionrun.FeatureRunServeHead, actionrun.FeatureRunSeatSpread, actionrun.FeatureRunRelay, "gpu"} {
		if slices.Contains(withdrawn.Features, capacity) {
			t.Fatalf("withdrawn features %v keep %s", withdrawn.Features, capacity)
		}
	}
	if len(withdrawn.Workers) != 0 || withdrawn.Capacity != nil {
		t.Fatalf("withdrawn capability lists capacity: %+v", withdrawn)
	}
	if _, err := actionrun.Encode(withdrawn); err != nil {
		t.Fatalf("withdrawn capability with circuit features does not encode: %v", err)
	}
}
