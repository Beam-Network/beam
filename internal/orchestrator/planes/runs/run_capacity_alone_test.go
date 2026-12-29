package runs

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const gib = int64(1 << 30)

func serveConnectors(t *testing.T, now time.Time, ceiling actionrun.CapacityCeiling) (*ActionConnector, *RunConnector) {
	t.Helper()
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: "worker_5", NodeID: "node_5", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	capacity := domain.Resources{CPUMillis: 2000, MemoryBytes: 2 * gib, ScratchBytes: 4 * gib}
	if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: "worker_5", NodeID: "node_5", Status: "active",
		Capabilities: []string{runseat.Capability, runseat.ServeCapability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Serve: true, NoServeHeads: true, CapacityCeiling: ceiling}
	a, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	a.AttachRunConnector(run)
	a.sharedAccepted.Store(true)
	return a, run
}

func serveOffer(id string, memory int64) *runcontrol.SeatOffer {
	return &runcontrol.SeatOffer{RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "serve", Lifetime: "session",
		Runtime: "oci", TrustLevel: "verified", Serve: &runcontrol.SeatOfferServe{Slot: "serve"},
		Resources: runcontrol.ResourceRequest{CPUMillis: 2000, MemoryBytes: memory, ScratchBytes: gib},
		Seats:     []runcontrol.OfferSeat{{SeatID: "s0-" + id, ExecutionID: "x-s0-" + id, AttemptID: "s0-" + id + "-a1", Attempt: 1}}}
}

func TestEmptyWorkerTakesTheSeatItsReportedRoomHolds(t *testing.T) {
	now := time.Now().UTC()
	a, run := serveConnectors(t, now, actionrun.CapacityCeiling{Memory: 1, VRAM: 0.8, Scratch: 0.9, CPU: 1})
	summary := a.capabilityReport(now).Capacity
	if len(summary.Rooms) != 1 || summary.Rooms[0].MemoryBytes != 2*gib || summary.Rooms[0].CPUMillis != 2000 {
		t.Fatalf("reported rooms %+v", summary.Rooms)
	}
	seats, err := run.provisionSeats(serveOffer("whole", 2*gib), now.Add(time.Minute))
	if err != nil || len(seats) != 1 || seats[0].workerID != "worker_5" {
		t.Fatalf("a seat of the reported room was not placed: %v %v", seats, err)
	}

	a, run = serveConnectors(t, now, DefaultCapacityCeiling())
	if room := a.capabilityReport(now).Capacity.Rooms[0]; room.MemoryBytes != scaled(2*gib, 0.8) {
		t.Fatalf("default ceiling room %+v", room)
	}
	if _, err := run.provisionSeats(serveOffer("alone", scaled(2*gib, capacityAlone)), now.Add(time.Minute)); err != nil {
		t.Fatalf("a seat within the lone-seat allowance was refused: %v", err)
	}
	_, run = serveConnectors(t, now, DefaultCapacityCeiling())
	if _, err := run.provisionSeats(serveOffer("over", scaled(2*gib, 0.96)), now.Add(time.Minute)); err == nil {
		t.Fatal("a seat over the lone-seat allowance was placed")
	}
}

func TestLoneSeatAllowanceIsAtLeastTheBudget(t *testing.T) {
	declared := domain.Resources{CPUMillis: 2000, MemoryBytes: 2 * gib, ScratchBytes: 4 * gib, GPUCount: 1}
	for _, ceiling := range []actionrun.CapacityCeiling{DefaultCapacityCeiling(), {Memory: 0.95, VRAM: 1, Scratch: 0.95, CPU: 1},
		{Memory: 1, VRAM: 1, Scratch: 1, CPU: 2}, {Memory: 0.5, VRAM: 0.5, Scratch: 0.5, CPU: 0.5}} {
		for _, h := range []float64{1, 0.75, 0.25} {
			placed := sharedRoom(declared, workerLoad{}, ceiling, h)
			reported := reportedRoom(declared, workerLoad{}, ceiling, h)
			if placed.CPUMillis < reported.CPUMillis || placed.MemoryBytes < reported.MemoryBytes ||
				placed.ScratchBytes < reported.ScratchBytes || placed.GPUCount < reported.GPUCount {
				t.Fatalf("ceiling %+v, h %v: an empty Worker takes %+v, less than its reported room %+v", ceiling, h, placed, reported)
			}
			if placed.MemoryBytes < scaled(scaled(declared.MemoryBytes, capacityAlone), h) || placed.CPUMillis < scaled(declared.CPUMillis, h) {
				t.Fatalf("ceiling %+v, h %v: the allowance %+v lost its lone-seat share", ceiling, h, placed)
			}
		}
	}

	model := newCapacityModel()
	model.seats["drun/s0"] = &seatMeasure{workerID: "worker_5"}
	health := &workerHealth{h: 1}
	usage := &domain.Usage{SampledAt: time.Now(), Workloads: []domain.WorkloadUsage{{WorkloadID: "x", AttemptID: "a", MemoryBytes: 2 * gib}}}
	seat := []seatView{{key: "drun/s0", workloadID: "x", attemptID: "a", serve: true, started: true,
		estimate: domain.Resources{CPUMillis: 2000, MemoryBytes: 2 * gib}}}
	if model.overBudget(time.Now(), health, usage, declared, actionrun.CapacityCeiling{Memory: 1, VRAM: 1, Scratch: 1, CPU: 1}, seat, nil,
		DefaultCapacityTuning()) {
		t.Fatal("a seat alone within the allowance is over budget")
	}
	if !model.overBudget(time.Now(), health, usage, declared, DefaultCapacityCeiling(), seat, nil, DefaultCapacityTuning()) {
		t.Fatal("a seat alone over 0.95 of declared memory under the default ceiling is not over budget")
	}
}

func TestSeatOfferRejectionsAreLoggedBounded(t *testing.T) {
	var output bytes.Buffer
	writer, flags := log.Writer(), log.Flags()
	log.SetOutput(&output)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(writer); log.SetFlags(flags) })
	lines := func() []string {
		var found []string
		for _, line := range strings.Split(output.String(), "\n") {
			if strings.HasPrefix(line, "reject seat offer ") {
				found = append(found, line)
			}
		}
		output.Reset()
		return found
	}

	run := &RunConnector{}
	start := time.Now()
	offer := serveOffer("full", 2*gib)
	run.logRejection(offer, "no_capacity", "no free Worker for seat s0-full (0 of 1 placed)", start)
	if got := lines(); len(got) != 1 || got[0] != "reject seat offer offer_full of run drun_full: no_capacity: no free Worker for seat s0-full (0 of 1 placed)" {
		t.Fatalf("first rejection: %q", got)
	}
	run.logRejection(offer, "no_capacity", "again", start.Add(20*time.Second))
	run.logRejection(offer, "no_capacity", "again", start.Add(40*time.Second))
	run.logRejection(offer, "policy_refused", "trust level external is not accepted here", start.Add(40*time.Second))
	run.logRejection(serveOffer("other", gib), "no_capacity", "another run", start.Add(40*time.Second))
	if got := lines(); len(got) != 2 || !strings.Contains(got[0], "policy_refused") || !strings.Contains(got[1], "drun_other") {
		t.Fatalf("within the minute: %q", got)
	}
	run.logRejection(offer, "no_capacity", "again", start.Add(61*time.Second))
	if got := lines(); len(got) != 1 || !strings.HasSuffix(got[0], "again (2 more since the last line)") {
		t.Fatalf("after the minute: %q", got)
	}

	run.logRejection(serveOffer("late", gib), "no_capacity", "late", start.Add(5*time.Minute))
	run.mu.Lock()
	notes := len(run.rejections)
	run.mu.Unlock()
	if notes != 1 {
		t.Fatalf("%d rejection notes kept", notes)
	}
}
