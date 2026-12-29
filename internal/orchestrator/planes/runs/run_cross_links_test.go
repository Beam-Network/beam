package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func crossCapable(t *testing.T, run *RunConnector, now time.Time) {
	t.Helper()
	for _, observation := range run.registry.Observations() {
		setWorker(t, run, now, observation.WorkerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitReverseCapability, runseat.CircuitRelayCapability,
				runseat.CircuitCrossCapability)
		})
	}
}

func TestCapabilityAdvertisesRunCircuitCross(t *testing.T) {
	now := time.Now()
	a, run := reachabilityConnectors(t, now)
	crossCapable(t, run, now)
	capability := a.capabilityReport(now)
	if !slices.Contains(capability.Features, actionrun.FeatureRunCircuitCross) || !slices.Contains(capability.Features, actionrun.FeatureRunCircuitReverse) {
		t.Fatalf("features with every Worker listing circuit.cross: %v", capability.Features)
	}
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("the capability with run.circuit.cross does not encode: %v", err)
	}

	setWorker(t, run, now, "worker_vps", func(observation *orchestrator.WorkerObservation) {
		observation.Capabilities = slices.DeleteFunc(observation.Capabilities, func(capability string) bool {
			return capability == runseat.CircuitCrossCapability
		})
	})
	if slices.Contains(a.capabilityReport(now).Features, actionrun.FeatureRunCircuitCross) {
		t.Fatal("run.circuit.cross advertised with a Worker not listing circuit.cross")
	}
	crossCapable(t, run, now)

	a.mu.Lock()
	a.crossOff, a.crossOffAt = true, time.Now()
	a.mu.Unlock()
	features := a.capabilityReport(now).Features
	if slices.Contains(features, actionrun.FeatureRunCircuitCross) || !slices.Contains(features, actionrun.FeatureRunCircuitReverse) {
		t.Fatalf("features after AR refused run.circuit.cross: %v", features)
	}
	a.mu.Lock()
	a.crossOffAt = time.Now().Add(-legacyRetry)
	a.mu.Unlock()
	if !slices.Contains(a.capabilityReport(now).Features, actionrun.FeatureRunCircuitCross) {
		t.Fatal("run.circuit.cross not tried again after legacyRetry")
	}

	a.mu.Lock()
	a.reverseOff, a.reverseOffAt = true, time.Now()
	a.mu.Unlock()
	if slices.Contains(a.capabilityReport(now).Features, actionrun.FeatureRunCircuitCross) {
		t.Fatal("run.circuit.cross without run.circuit.reverse")
	}
}

func TestSeatProvisionedNamesAHomeWorkersIdentityOnceCrossAccepted(t *testing.T) {
	now := time.Now()
	a, run := reachabilityConnectors(t, now)
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	nodeID := runcontrol.CircuitNodeID(public)
	capacity := domain.Resources{CPUMillis: 2000, MemoryBytes: 2 * gib, ScratchBytes: 4 * gib}
	if err := run.registry.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: "worker_home", NodeID: nodeID, Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := run.registry.UpdateObservation(orchestrator.WorkerObservation{WorkerID: "worker_home", NodeID: nodeID, NodePublicKey: public,
		Status: "active", Capabilities: []string{runseat.Capability, runseat.ServeCapability, runseat.CircuitReverseCapability, runseat.CircuitRelayCapability,
			runseat.CircuitCrossCapability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	offer := serveOffer("cross", gib)
	seats := []*runSeat{{runID: offer.RunID, seatID: "s0", attemptID: "a0", workerID: "worker_home"},
		{runID: offer.RunID, seatID: "s1", attemptID: "a1", workerID: "worker_5"}, {runID: offer.RunID, seatID: "s2", attemptID: "a2", workerID: "worker_vps"}}
	a.reachabilityAccepted.Store(true)
	if provisioned := run.seatProvisioned(offer, seats); provisioned.Seats[0].Circuit != nil {
		t.Fatalf("a home Worker's identity before AR accepted run.circuit.cross: %+v", provisioned.Seats[0])
	}
	a.crossAccepted.Store(true)
	provisioned := run.seatProvisioned(offer, seats)
	home := provisioned.Seats[0]
	if home.Circuit == nil || home.Circuit.NodeID != nodeID || home.Circuit.Endpoint != "" || home.Reachability != actionrun.ReachabilityRelayOnly {
		t.Fatalf("the home Worker's seat: %+v (circuit %+v)", home, home.Circuit)
	}

	if provisioned.Seats[1].Circuit != nil || provisioned.Seats[2].Circuit == nil || provisioned.Seats[2].Circuit.Endpoint == "" {
		t.Fatalf("other seats: %+v", provisioned.Seats)
	}
	if _, err := runcontrol.Encode(provisioned); err != nil {
		t.Fatalf("seat_provisioned with a home Worker's identity does not encode: %v", err)
	}
}

func TestPlanRelaysKeepsTheLowestRelayOfAWorkerPair(t *testing.T) {
	now := time.Now().UTC()
	run := linkConnector(t, now, false, false, false)
	for _, workerID := range []string{"worker_home1", "worker_home2"} {
		setWorker(t, run, now, workerID, func(observation *orchestrator.WorkerObservation) {
			observation.Capabilities = append(observation.Capabilities, runseat.CircuitRelayCapability)
		})
	}
	run.mu.Lock()
	for _, seat := range []struct{ id, worker string }{{"s0", "worker_home1"}, {"s2", "worker_home1"}, {"s1", "worker_home2"}, {"s3", "worker_home2"}} {
		run.seats[runSeatKey("drun_k", seat.id)] = &runSeat{runID: "drun_k", seatID: seat.id, attemptID: "att_" + seat.id, workerID: seat.worker}
	}
	run.mu.Unlock()
	runtime := runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://203.0.113.10:7443", TLSCertificateSHA256: tlsLikeDigest("d"),
		ExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)}
	for _, pair := range []struct{ relay, a, b string }{{"rl_9", "s0", "s1"}, {"rl_3", "s1", "s2"}, {"rl_5", "s2", "s3"}, {"rl_7", "s3", "s0"}} {
		for _, end := range [][2]string{{pair.a, pair.b}, {pair.b, pair.a}} {
			run.handleRelayRoute(context.Background(), &runcontrol.RelayRoute{Header: runcontrol.Header{Type: "relay_route", SchemaVersion: runcontrol.RunOrchSchemaVersion,
				MessageID: "rt_" + pair.relay + end[0]}, RunID: "drun_k", RelayID: pair.relay, SeatID: end[0], AttemptID: "att_" + end[0],
				Peer: runcontrol.RelayPeer{SeatID: end[1], AttemptID: "att_" + end[1], Hotkey: "hotkey"}, Runtime: runtime,
				Ticket: runcontrol.LaneTicketGrant{TicketID: "t", Token: strings.Repeat(end[0][1:], 43), ExpiresAt: runtime.ExpiresAt}})
		}
	}
	peers := []circuit.Peer{{WorkerID: "worker_home1", NodeID: "node_worker_home1"}, {WorkerID: "worker_home2", NodeID: "node_worker_home2"}}
	for range 20 {
		run.mu.Lock()
		relays := run.planRelaysLocked("drun_k", peers, nil)
		run.mu.Unlock()
		if len(relays) != 1 || relays[0].RelayID != "rl_3" {
			t.Fatalf("relays of the Worker pair: %+v (want rl_3 only)", relays)
		}
	}
}
