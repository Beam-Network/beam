package reachability

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

func nodeKey(name string) ed25519.PublicKey {
	seed := sha256.Sum256([]byte(name))
	return ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey)
}

func nodeID(name string) string { return circuit.NodeID(nodeKey(name)) }

type fakeNetwork struct {
	mu        sync.Mutex
	reachable map[string]bool
	probes    map[string]int
}

func (n *fakeNetwork) probe(_ context.Context, endpoint, nodeID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.probes[endpoint]++
	if !n.reachable[endpoint+"|"+nodeID] {
		return errors.New("connection refused")
	}
	return nil
}

func (n *fakeNetwork) count(endpoint string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.probes[endpoint]
}

func TestProberClassesFollowTheDialBackProbe(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	network := &fakeNetwork{reachable: map[string]bool{"203.0.113.10:7443|" + nodeID("a"): true}, probes: map[string]int{}}
	observations := []orchestrator.WorkerObservation{

		{WorkerID: "worker-a", NodeID: nodeID("a"), NodePublicKey: nodeKey("a"), CircuitEndpoint: "203.0.113.10:7443"},

		{WorkerID: "worker-b", NodeID: nodeID("b"), NodePublicKey: nodeKey("b")},

		{WorkerID: "worker-c", NodeID: nodeID("c"), NodePublicKey: nodeKey("c"), CircuitEndpoint: "198.51.100.7:7443"},
	}
	current := func() []orchestrator.WorkerObservation {
		for index := range observations {
			observations[index].ObservedAt = now
		}
		return observations
	}
	prober := NewProber(current, network.probe, 3*time.Minute, 30*time.Second)
	prober.now = func() time.Time { return now }
	class := func(index int) string { return prober.Class(observations[index]) }

	if got := class(0); got != actionrun.ReachabilityRelayOnly {
		t.Fatalf("unprobed endpoint: %s, want relay_only", got)
	}
	prober.Sweep(context.Background())
	prober.Wait()
	for index, want := range []string{actionrun.ReachabilityDirect, actionrun.ReachabilityRelayOnly, actionrun.ReachabilityRelayOnly} {
		if got := class(index); got != want {
			t.Fatalf("%s: %s, want %s", observations[index].WorkerID, got, want)
		}
	}
	if network.count("") != 0 {
		t.Fatal("a Worker without an endpoint was probed")
	}

	now = now.Add(10 * time.Second)
	prober.Sweep(context.Background())
	prober.Wait()
	if network.count("203.0.113.10:7443") != 1 || network.count("198.51.100.7:7443") != 1 {
		t.Fatalf("probed again within the retry: %v", network.probes)
	}
	now = now.Add(30 * time.Second)
	prober.Sweep(context.Background())
	prober.Wait()
	if network.count("203.0.113.10:7443") != 1 || network.count("198.51.100.7:7443") != 2 {
		t.Fatalf("after the retry: %v", network.probes)
	}

	network.mu.Lock()
	network.reachable["198.51.100.7:7443|"+nodeID("c")] = true
	network.mu.Unlock()
	now = now.Add(30 * time.Second)
	prober.Sweep(context.Background())
	prober.Wait()
	if got := class(2); got != actionrun.ReachabilityDirect {
		t.Fatalf("forwarded port: %s, want direct", got)
	}

	network.mu.Lock()
	delete(network.reachable, "203.0.113.10:7443|"+nodeID("a"))
	network.mu.Unlock()
	now = now.Add(3 * time.Minute)
	prober.Sweep(context.Background())
	prober.Wait()
	if got := class(0); got != actionrun.ReachabilityRelayOnly {
		t.Fatalf("endpoint gone: %s, want relay_only", got)
	}

	observations[2].CircuitEndpoint = "198.51.100.8:7443"
	if got := class(2); got != actionrun.ReachabilityRelayOnly {
		t.Fatalf("changed endpoint before its probe: %s, want relay_only", got)
	}
	prober.Sweep(context.Background())
	prober.Wait()
	if network.count("198.51.100.8:7443") != 1 {
		t.Fatalf("a changed endpoint was not probed at once: %v", network.probes)
	}

	network.mu.Lock()
	network.reachable["198.51.100.8:7443|"+nodeID("c")] = true
	network.mu.Unlock()
	now = now.Add(time.Minute)
	prober.Sweep(context.Background())
	prober.Wait()
	if got := class(2); got != actionrun.ReachabilityDirect {
		t.Fatalf("new endpoint answers: %s, want direct", got)
	}
	now = now.Add(6*time.Minute + time.Second)
	if got := class(2); got != actionrun.ReachabilityRelayOnly {
		t.Fatalf("stale probe: %s, want relay_only", got)
	}
}

func TestProberForgetsWorkersThatLeave(t *testing.T) {
	now := time.Now()
	network := &fakeNetwork{reachable: map[string]bool{"203.0.113.10:7443|" + nodeID("a"): true}, probes: map[string]int{}}
	observations := []orchestrator.WorkerObservation{{WorkerID: "worker-a", NodeID: nodeID("a"), NodePublicKey: nodeKey("a"), CircuitEndpoint: "203.0.113.10:7443", ObservedAt: now}}
	prober := NewProber(func() []orchestrator.WorkerObservation { return observations }, network.probe, 0, 0)
	prober.now = func() time.Time { return now }
	prober.Sweep(context.Background())
	prober.Wait()
	if len(prober.records) != 1 {
		t.Fatalf("records: %v", prober.records)
	}

	now = now.Add(2 * time.Minute)
	prober.Sweep(context.Background())
	prober.Wait()
	if len(prober.records) != 0 || network.count("203.0.113.10:7443") != 1 {
		t.Fatalf("a Worker gone stays: %v, probes %v", prober.records, network.probes)
	}
}

func TestProberSchedulesWorkersIndependently(t *testing.T) {
	now := time.Now()
	release := make(chan struct{})
	var mu sync.Mutex
	probes := map[string]int{}
	probe := func(ctx context.Context, endpoint, _ string) error {
		mu.Lock()
		probes[endpoint]++
		mu.Unlock()
		if endpoint == "198.51.100.7:7443" {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return errors.New("i/o timeout")
		}
		return nil
	}
	observations := []orchestrator.WorkerObservation{
		{WorkerID: "worker-slow", NodeID: nodeID("s"), NodePublicKey: nodeKey("s"), CircuitEndpoint: "198.51.100.7:7443", ObservedAt: now},
		{WorkerID: "worker-a", NodeID: nodeID("a"), NodePublicKey: nodeKey("a"), CircuitEndpoint: "203.0.113.10:7443", ObservedAt: now},
		{WorkerID: "worker-bad", NodeID: nodeID("b"), NodePublicKey: nodeKey("b"), CircuitEndpoint: "no port here", ObservedAt: now},
	}
	prober := NewProber(func() []orchestrator.WorkerObservation { return observations }, probe, 0, 0)
	prober.now = func() time.Time { return now }
	prober.Sweep(context.Background())

	deadline := time.Now().Add(5 * time.Second)
	for prober.Class(observations[1]) != actionrun.ReachabilityDirect {
		if time.Now().After(deadline) {
			t.Fatal("worker-a waited for worker-slow's probe")
		}
		time.Sleep(time.Millisecond)
	}
	prober.Sweep(context.Background())
	mu.Lock()
	slow := probes["198.51.100.7:7443"]
	mu.Unlock()
	if slow != 1 {
		t.Fatalf("worker-slow probed %d times while its probe ran", slow)
	}
	close(release)
	prober.Wait()
	if probes["no port here"] != 0 || prober.Class(observations[2]) != actionrun.ReachabilityRelayOnly {
		t.Fatalf("an endpoint the contracts cannot carry was probed or trusted: %v", probes)
	}
}

func TestProberNeedsTheProvenNodeKey(t *testing.T) {
	now := time.Now()
	network := &fakeNetwork{reachable: map[string]bool{"203.0.113.10:7443|" + nodeID("a"): true}, probes: map[string]int{}}
	observations := []orchestrator.WorkerObservation{
		{WorkerID: "worker-a", NodeID: nodeID("a"), NodePublicKey: nodeKey("b"), CircuitEndpoint: "203.0.113.10:7443", ObservedAt: now},

		{WorkerID: "worker-b", NodeID: nodeID("a"), CircuitEndpoint: "203.0.113.10:7443", ObservedAt: now},
	}
	prober := NewProber(func() []orchestrator.WorkerObservation { return observations }, network.probe, 0, 0)
	prober.Sweep(context.Background())
	prober.Wait()
	if network.count("203.0.113.10:7443") != 0 || prober.Class(observations[0]) != actionrun.ReachabilityRelayOnly ||
		prober.Class(observations[1]) != actionrun.ReachabilityRelayOnly {
		t.Fatalf("a Worker with another node key was probed or trusted: %v", network.probes)
	}
}
