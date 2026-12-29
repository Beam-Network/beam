package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestLaneSeatsShareWorkers(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	both := []string{runseat.Capability, runseat.StreamsCapability}

	workers := streamWorkers(t, now, map[string][]string{"worker_a": both, "worker_b": both, "worker_c": both})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	offer := func(id string, seats int, lanes bool) *runcontrol.SeatOffer {
		value := &runcontrol.SeatOffer{RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "stage", Lifetime: "session",
			Runtime: "oci", TrustLevel: "verified", Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 1 << 28, ScratchBytes: 1 << 28}}
		for index := range seats {
			value.Seats = append(value.Seats, runcontrol.OfferSeat{SeatID: fmt.Sprintf("seat_%s_%d", id, index), ExecutionID: fmt.Sprintf("exe_%s_%d", id, index),
				AttemptID: fmt.Sprintf("att_%s_%d", id, index), Attempt: 1})
		}
		if lanes {
			value.Streams = &runcontrol.SeatOfferStreams{EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k"},
				Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage"}}}
		}
		return value
	}
	placed := func(seats []*runSeat, err error) map[string]int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		count := map[string]int{}
		for _, seat := range seats {
			count[seat.workerID]++
		}
		return count
	}

	first := placed(run.provisionSeats(offer("one", 3, true), now.Add(time.Minute)))
	if len(first) != 1 {
		t.Fatalf("three lane seats spread over %v", first)
	}
	var packed string
	for worker := range first {
		packed = worker
	}

	second := placed(run.provisionSeats(offer("two", 2, true), now.Add(time.Minute)))
	if second[packed] != 1 || len(second) != 2 {
		t.Fatalf("second lane offer placed %v (%s holds three unstarted seats)", second, packed)
	}

	third := placed(run.provisionSeats(offer("three", 1, false), now.Add(time.Minute)))
	for worker := range third {
		if second[worker] > 0 || worker == packed {
			t.Fatalf("a seat without lanes shares %s", worker)
		}
	}
	if _, err := run.provisionSeats(offer("four", 1, false), now.Add(time.Minute)); err == nil {
		t.Fatal("a seat without lanes placed on a Worker holding seats")
	}

	fifth := placed(run.provisionSeats(offer("five", 2, true), now.Add(time.Minute)))
	for worker := range fifth {
		if third[worker] > 0 {
			t.Fatalf("lane seats share %s with a seat without lanes", worker)
		}
	}
}
