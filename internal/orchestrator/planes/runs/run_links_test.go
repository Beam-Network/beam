//go:build unix

package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/reachability"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestCircuitLinked(t *testing.T) {
	direct, home, punchable := actionrun.ReachabilityDirect, actionrun.ReachabilityRelayOnly, actionrun.ReachabilityPunchable
	for _, test := range []struct {
		a, b    string
		reverse bool
		want    bool
	}{
		{direct, direct, false, true},
		{direct, home, false, false},
		{direct, home, true, true},
		{home, direct, true, true},
		{home, home, true, false},
		{punchable, home, true, false},
		{direct, punchable, true, true},
	} {
		if got := circuitLinked(test.a, test.b, test.reverse); got != test.want {
			t.Errorf("circuitLinked(%s, %s, reverse %t) = %t, want %t", test.a, test.b, test.reverse, got, test.want)
		}
	}
}

func linkConnector(t *testing.T, now time.Time, probed, accepted, failAll bool) *RunConnector {
	t.Helper()
	both := []string{runseat.Capability, runseat.StreamsCapability}
	workers := streamWorkers(t, now, map[string][]string{"worker_home1": both, "worker_home2": both})
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	nodeID := runcontrol.CircuitNodeID(public)
	if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: "worker_vps", NodeID: nodeID, Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	vps, _ := workers.Observation("worker_home1")
	vps.WorkerID, vps.NodeID, vps.NodePublicKey, vps.CircuitEndpoint = "worker_vps", nodeID, public, "203.0.113.10:7443"
	if err := workers.UpdateObservation(vps, now); err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	if probed {
		prober := reachability.NewProber(workers.Observations, func(_ context.Context, endpoint, _ string) error {
			if endpoint == "203.0.113.10:7443" && !failAll {
				return nil
			}
			return errors.New("connection refused")
		}, 0, 0)
		prober.Sweep(context.Background())
		prober.Wait()
		run.AttachReachability(prober)
		run.reachabilityAccepted = func() bool { return accepted }
	}
	return run
}

func enableReverse(t *testing.T, run *RunConnector, now time.Time) {
	t.Helper()
	for _, observation := range run.registry.Observations() {
		setWorker(t, run, now, observation.WorkerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitReverseCapability)
		})
	}
	if !run.reverseDial() {
		t.Fatal("reverse dial is off with every Worker listing circuit.reverse")
	}
}

func setWorker(t *testing.T, run *RunConnector, now time.Time, workerID string, change func(*orchestrator.WorkerObservation)) {
	t.Helper()
	observation, _ := run.registry.Observation(workerID)
	change(&observation)
	if err := run.registry.UpdateObservation(observation, now); err != nil {
		t.Fatal(err)
	}
}

func linkOffer(id string, seats int, small bool, to string) *runcontrol.SeatOffer {
	memory := int64(3 << 28)
	if small {
		memory = 1 << 28
	}
	offer := &runcontrol.SeatOffer{RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "stage", Lifetime: "session",
		Runtime: "oci", TrustLevel: "verified", Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: memory, ScratchBytes: 1 << 20},
		Streams: &runcontrol.SeatOfferStreams{EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k"},
			Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: to, Pair: runcontrol.PairRule{All: true}}}}}
	for index := range seats {
		offer.Seats = append(offer.Seats, runcontrol.OfferSeat{SeatID: fmt.Sprintf("seat_%s_%d", id, index), ExecutionID: fmt.Sprintf("exe_%s_%d", id, index),
			AttemptID: fmt.Sprintf("att_%s_%d", id, index), Attempt: 1})
	}
	return offer
}

func placedOn(seats []*runSeat) string {
	workers := []string{}
	for _, seat := range seats {
		workers = append(workers, seat.workerID)
	}
	return strings.Join(workers, ",")
}

func refusedForLinks(t *testing.T, run *RunConnector, offer *runcontrol.SeatOffer, now time.Time) {
	t.Helper()
	seats, err := run.provisionSeats(offer, now.Add(time.Minute))
	if err == nil || !strings.HasPrefix(err.Error(), pairUnreachable+": ") {
		t.Fatalf("offer %s: placed %s, %v; want refused %s", offer.OfferID, placedOn(seats), err, pairUnreachable)
	}
	if len(run.seats) != 0 {
		t.Fatalf("seats provisioned for a refused offer: %v", run.seats)
	}
}

func TestLaneOfferPlacesLinkedWorkers(t *testing.T) {
	now := time.Now().UTC()
	place := func(run *RunConnector, offer *runcontrol.SeatOffer) string {
		t.Helper()
		seats, err := run.provisionSeats(offer, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("offer %s: %v", offer.OfferID, err)
		}
		return placedOn(seats)
	}

	if on := place(linkConnector(t, now, true, true, false), linkOffer("small", 2, true, "stage")); on != "worker_vps,worker_vps" {
		t.Fatalf("small seats: %s", on)
	}

	refusedForLinks(t, linkConnector(t, now, true, true, false), linkOffer("noreverse", 2, false, "stage"), now)

	run := linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	if on := place(run, linkOffer("reverse", 2, false, "stage")); !strings.HasPrefix(on, "worker_vps,worker_home") {
		t.Fatalf("with reverse dial: %s", on)
	}

	run = linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	refusedForLinks(t, run, linkOffer("three", 3, false, "stage"), now)

	run.relaysAccepted = func() bool { return true }
	for _, observation := range run.registry.Observations() {
		setWorker(t, run, now, observation.WorkerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitRelayCapability)
		})
	}
	if on := place(run, linkOffer("relayed", 3, false, "stage")); strings.Count(on, ",") != 2 {
		t.Fatalf("three seats with relays: %s", on)
	}

	run = linkConnector(t, now, true, true, false)
	setWorker(t, run, now, "worker_home1", func(observation *orchestrator.WorkerObservation) {
		observation.Total.MemoryBytes, observation.Available.MemoryBytes = 2<<30, 2<<30
	})
	if on := place(run, linkOffer("inhost", 2, false, "stage")); on != "worker_home1,worker_home1" {
		t.Fatalf("two seats a home Worker holds: %s", on)
	}

	if on := place(linkConnector(t, now, true, true, false), linkOffer("elsewhere", 3, false, "client")); strings.Count(on, ",") != 2 {
		t.Fatalf("seats without pairs among them: %s", on)
	}

	chainOffer := linkOffer("chain", 2, false, "stage")
	chainOffer.Streams.Lanes = map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Pair: runcontrol.PairRule{Shard: "next"}}}
	if on := place(linkConnector(t, now, true, true, false), chainOffer); !strings.HasPrefix(on, "worker_vps,worker_home") {
		t.Fatalf("a chain: %s", on)
	}
	ringOffer := linkOffer("ring", 2, false, "client")
	ringOffer.Streams.Groups = map[string]runcontrol.StreamGroup{"all": {Role: "stage"}}
	ringOffer.Streams.Collectives = map[string]runcontrol.LaneCollective{"reduce": {Group: "all", Op: "all-reduce", Medium: "lanes", MaxBytes: 1 << 20}}
	if on := place(linkConnector(t, now, true, true, false), ringOffer); !strings.HasPrefix(on, "worker_vps,worker_home") {
		t.Fatalf("a ring: %s", on)
	}

	run = linkConnector(t, now, true, true, false)
	setWorker(t, run, now, "worker_home1", func(observation *orchestrator.WorkerObservation) {
		observation.Total.MemoryBytes, observation.Available.MemoryBytes = 4<<30, 4<<30
		observation.Total.CPUMillis, observation.Available.CPUMillis = 1500, 1500
	})
	setWorker(t, run, now, "worker_home2", func(observation *orchestrator.WorkerObservation) {
		observation.Total.MemoryBytes, observation.Available.MemoryBytes = 2<<30, 2<<30
	})
	if on := place(run, linkOffer("alone", 2, false, "stage")); on != "worker_home2,worker_home2" {
		t.Fatalf("a Worker that holds every seat: %s", on)
	}

	huge := linkOffer("huge", 2, false, "stage")
	huge.Resources.MemoryBytes = 8 << 30
	if _, err := linkConnector(t, now, true, true, false).provisionSeats(huge, now.Add(time.Minute)); err == nil || strings.HasPrefix(err.Error(), pairUnreachable) {
		t.Fatalf("no Worker fits: %v", err)
	}

	if _, err := linkConnector(t, now, true, true, false).provisionSeats(linkOffer("four", 4, false, "stage"), now.Add(time.Minute)); err == nil ||
		strings.HasPrefix(err.Error(), pairUnreachable) {
		t.Fatalf("an offer the cluster cannot hold: %v", err)
	}

	within := linkOffer("within", 3, false, "stage")
	within.Streams.Lanes = map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Pair: runcontrol.PairRule{All: true, Within: "g"}}}
	if on := place(linkConnector(t, now, true, true, false), within); !strings.HasPrefix(on, "worker_vps,") || strings.Count(on, ",") != 2 {
		t.Fatalf("pair.all within a group: %s", on)
	}

	if on := place(linkConnector(t, now, true, true, false), linkOffer("one", 1, false, "stage")); on == "" {
		t.Fatal("a single seat was not placed")
	}

	run = linkConnector(t, now, true, false, false)
	if on := place(run, linkOffer("unaccepted", 3, false, "stage")); strings.Count(on, ",") != 2 {
		t.Fatalf("classes not accepted: %s", on)
	}

	run = linkConnector(t, now, false, false, false)
	if on := place(run, linkOffer("legacy", 3, false, "stage")); strings.Count(on, ",") != 2 {
		t.Fatalf("without a prober: %s", on)
	}
}

func exchangeOffer(run, id string, seats int) *runcontrol.SeatOffer {
	offer := &runcontrol.SeatOffer{RunID: "drun_" + run, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "workers", Lifetime: "session",
		Runtime: "oci", TrustLevel: "verified", Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 3 << 28, ScratchBytes: 1 << 20}}
	for index := range seats {
		offer.Seats = append(offer.Seats, runcontrol.OfferSeat{SeatID: fmt.Sprintf("seat_%s_%d", id, index), ExecutionID: fmt.Sprintf("exe_%s_%d", id, index),
			AttemptID: fmt.Sprintf("att_%s_%d", id, index), Attempt: 1})
	}
	return offer
}

func TestOfferWithoutLanesPlacesExchangeLinkedWorkers(t *testing.T) {
	now := time.Now().UTC()
	place := func(run *RunConnector, offer *runcontrol.SeatOffer) string {
		t.Helper()
		seats, err := run.provisionSeats(offer, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("offer %s: %v", offer.OfferID, err)
		}
		return placedOn(seats)
	}
	refused := func(run *RunConnector, offer *runcontrol.SeatOffer) {
		t.Helper()
		before := len(run.seats)
		seats, err := run.provisionSeats(offer, now.Add(time.Minute))
		if err == nil || !strings.HasPrefix(err.Error(), pairUnreachable+": ") || !strings.Contains(err.Error(), "without a relay") {
			t.Fatalf("offer %s: placed %s, %v; want refused %s", offer.OfferID, placedOn(seats), err, pairUnreachable)
		}
		if len(run.seats) != before {
			t.Fatalf("seats provisioned for a refused offer: %v", run.seats)
		}
	}

	run := linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	if on := place(run, exchangeOffer("two", "two", 2)); !strings.HasPrefix(on, "worker_vps,worker_home") {
		t.Fatalf("two seats with reverse dial: %s", on)
	}

	run = linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	run.relaysAccepted = func() bool { return true }
	for _, observation := range run.registry.Observations() {
		setWorker(t, run, now, observation.WorkerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitRelayCapability)
		})
	}
	refused(run, exchangeOffer("three", "three", 3))

	refused(linkConnector(t, now, true, true, false), exchangeOffer("noreverse", "noreverse", 2))

	run = linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	setWorker(t, run, now, "worker_home1", func(observation *orchestrator.WorkerObservation) {
		observation.Total.MemoryBytes, observation.Available.MemoryBytes = 2<<30, 2<<30
	})
	if on := place(run, exchangeOffer("held", "first", 1)); on != "worker_home1" {
		t.Fatalf("the first seat: %s", on)
	}
	if on := place(run, exchangeOffer("held", "next", 1)); on != "worker_vps" {
		t.Fatalf("the next seat of the run: %s", on)
	}

	refused(run, exchangeOffer("held", "third", 1))
	if on := place(run, exchangeOffer("other", "lone", 1)); on != "worker_home2" {
		t.Fatalf("another run's lone seat: %s", on)
	}

	if on := place(linkConnector(t, now, true, false, false), exchangeOffer("unaccepted", "unaccepted", 3)); strings.Count(on, ",") != 2 {
		t.Fatalf("classes not accepted: %s", on)
	}
}

func chainLaneOffer(run, id string, seats int, large bool) *runcontrol.SeatOffer {
	offer := linkOffer(id, seats, !large, "chain")
	offer.RunID, offer.Role = "drun_"+run, "chain"
	offer.Streams.Lanes = map[string]runcontrol.StreamLane{"activations": {From: "chain", To: "chain", Pair: runcontrol.PairRule{Shard: "next"}}}
	return offer
}

func TestCrossOfferSeatsPlaceExchangeLinkedWorkers(t *testing.T) {
	now := time.Now().UTC()
	place := func(run *RunConnector, offer *runcontrol.SeatOffer) string {
		t.Helper()
		seats, err := run.provisionSeats(offer, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("offer %s: %v", offer.OfferID, err)
		}
		return placedOn(seats)
	}
	refused := func(run *RunConnector, offer *runcontrol.SeatOffer, rule string) {
		t.Helper()
		before := len(run.seats)
		seats, err := run.provisionSeats(offer, now.Add(time.Minute))
		if err == nil || !strings.HasPrefix(err.Error(), pairUnreachable+": ") || !strings.Contains(err.Error(), rule) {
			t.Fatalf("offer %s: placed %s, %v; want refused %s (%s)", offer.OfferID, placedOn(seats), err, pairUnreachable, rule)
		}
		if len(run.seats) != before {
			t.Fatalf("seats provisioned for a refused offer: %v", run.seats)
		}
	}

	full := func(run *RunConnector, taken bool) {
		setWorker(t, run, now, "worker_vps", func(observation *orchestrator.WorkerObservation) {
			observation.Available.MemoryBytes = observation.Total.MemoryBytes
			if taken {
				observation.Available.MemoryBytes = 0
			}
		})
	}
	other := func(on string) string {
		if on == "worker_home1" {
			return "worker_home2"
		}
		return "worker_home1"
	}

	run := linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	full(run, true)
	chain := place(run, chainLaneOffer("lanes", "chain", 2, false))
	home, _, _ := strings.Cut(chain, ",")
	if chain != home+","+home || !strings.HasPrefix(home, "worker_home") {
		t.Fatalf("the chain: %s", chain)
	}
	refused(run, exchangeOffer("lanes", "whole", 1), "without a relay with the run's other Workers here")
	full(run, false)
	if on := place(run, exchangeOffer("lanes", "whole_again", 1)); on != "worker_vps" {
		t.Fatalf("the whole seat with the public Worker free: %s", on)
	}

	wholeFirst := func() *RunConnector {
		run := linkConnector(t, now, true, true, false)
		enableReverse(t, run, now)
		setWorker(t, run, now, "worker_home1", func(observation *orchestrator.WorkerObservation) {
			observation.Total.MemoryBytes, observation.Available.MemoryBytes = 2<<30, 2<<30
		})
		if on := place(run, exchangeOffer("whole", "whole", 1)); on != "worker_home1" {
			t.Fatalf("the whole seat: %s", on)
		}
		return run
	}
	run = wholeFirst()
	refused(run, chainLaneOffer("whole", "large", 2, true), "without a relay with the Workers of the run's seats without lanes here")
	if on := place(run, chainLaneOffer("whole", "small", 2, false)); on != "worker_vps,worker_vps" {
		t.Fatalf("a chain that fits the public Worker: %s", on)
	}

	run = wholeFirst()
	run.relaysAccepted = func() bool { return true }
	for _, observation := range run.registry.Observations() {
		setWorker(t, run, now, observation.WorkerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitRelayCapability)
		})
	}
	ring := linkOffer("ring", 2, false, "stage")
	ring.RunID = "drun_whole"
	refused(run, ring, "links with the offer's other Workers, and without a relay with the Workers of the run's seats without lanes here")

	run = linkConnector(t, now, true, true, false)
	enableReverse(t, run, now)
	full(run, true)
	home, _, _ = strings.Cut(place(run, chainLaneOffer("lanes", "chain", 2, false)), ",")
	if on := place(run, exchangeOffer("another", "lone", 1)); on != other(home) {
		t.Fatalf("another run's lone seat: %s", on)
	}

	run = linkConnector(t, now, true, false, false)
	full(run, true)
	home, _, _ = strings.Cut(place(run, chainLaneOffer("unaccepted", "chain", 2, false)), ",")
	if on := place(run, exchangeOffer("unaccepted", "whole", 1)); on != other(home) {
		t.Fatalf("classes not accepted: %s", on)
	}
}

func TestPlanEndpointFollowsTheClassARRead(t *testing.T) {
	now := time.Now().UTC()
	run := linkConnector(t, now, true, true, true)
	vps, _ := run.registry.Observation("worker_vps")
	seats := run.seatProvisioned(linkOffer("planned", 1, true, "stage"), []*runSeat{{runID: "drun_planned", seatID: "s0", attemptID: "a0", workerID: "worker_vps"}})
	seat := &runSeat{workerID: "worker_vps", reportedClass: seats.Seats[0].Reachability}
	if seat.reportedClass != actionrun.ReachabilityRelayOnly {
		t.Fatalf("AR read %q, want relay_only", seat.reportedClass)
	}
	if got := planEndpoint(vps, []*runSeat{seat}, false); got != "" {
		t.Fatalf("an endpoint AR read as unverified: %q, want dial_only", got)
	}
	if got := planEndpoint(vps, []*runSeat{seat}, true); got != vps.CircuitEndpoint {
		t.Fatalf("a cross plan keeps the endpoint: %q", got)
	}

	if got := planEndpoint(vps, []*runSeat{{reportedClass: actionrun.ReachabilityDirect}}, false); got != vps.CircuitEndpoint {
		t.Fatalf("an endpoint AR read as direct: %q", got)
	}

	for _, seats := range [][]*runSeat{{seat, {reportedClass: actionrun.ReachabilityDirect}}, {{reportedClass: actionrun.ReachabilityDirect}, seat}} {
		if got := planEndpoint(vps, seats, false); got != vps.CircuitEndpoint {
			t.Fatalf("a Worker with a seat read direct: %q", got)
		}
	}

	run.reachabilityAccepted = func() bool { return false }
	seats = run.seatProvisioned(linkOffer("legacy", 1, true, "stage"), []*runSeat{{runID: "drun_legacy", seatID: "s1", attemptID: "a1", workerID: "worker_vps"}})
	if seats.Seats[0].Reachability != "" {
		t.Fatalf("a class went out before AR accepted classes: %q", seats.Seats[0].Reachability)
	}
}

func TestReverseDialPeersWithOlderWorkers(t *testing.T) {
	now := time.Now().UTC()
	run := linkConnector(t, now, false, false, false)
	enableReverse(t, run, now)
	peer := func(workerID, endpoint string) circuit.Peer {
		return circuit.Peer{WorkerID: workerID, NodeID: "node_" + workerID, Endpoint: endpoint}
	}
	older := func(workerID string) {
		setWorker(t, run, now, workerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = []string{runseat.Capability, runseat.StreamsCapability}
		})
	}
	all := []circuit.Peer{peer("worker_vps", "203.0.113.10:7443"), peer("worker_home1", ""), peer("worker_home2", "")}
	if kept, out := run.reverseDialPeersLocked(slices.Clone(all), false); len(kept) != 3 || out != 0 {
		t.Fatalf("every Worker capable: kept %v, out %d", kept, out)
	}
	if kept, out := run.reverseDialPeersLocked(slices.Clone(all), true); len(kept) != 1 || out != 2 {
		t.Fatalf("a cross plan: kept %v, out %d", kept, out)
	}
	older("worker_home2")
	if kept, out := run.reverseDialPeersLocked(slices.Clone(all), false); len(kept) != 2 || out != 1 || kept[1].WorkerID != "worker_home1" {
		t.Fatalf("an older home Worker: kept %v, out %d", kept, out)
	}
	older("worker_vps")
	if kept, out := run.reverseDialPeersLocked(slices.Clone(all), false); len(kept) != 1 || out != 2 || kept[0].WorkerID != "worker_vps" {
		t.Fatalf("an older Worker with an endpoint: kept %v, out %d", kept, out)
	}
}
