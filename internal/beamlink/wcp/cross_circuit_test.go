package wcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestWCPCrossCircuitForeignPeers(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	orchestratorRegistry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-cross", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	orchestrator, err := NewServer("orchestrator-cross", orchestratorRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = orchestrator.Serve(ctx, listener) }()

	publicKey, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	identity := domain.Identity{WorkerID: "worker-own", OrchestratorID: "orchestrator-cross", NodeID: NodeID(publicKey), InstanceID: "instance-own"}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: identity.OrchestratorID, WorkerID: identity.WorkerID,
		NodeID: identity.NodeID, Status: "active"}, time.Now()); err != nil {
		t.Fatal(err)
	}

	idlePublic, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: identity.OrchestratorID, WorkerID: "worker-idle",
		NodeID: NodeID(idlePublic), Status: "active"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	governor, _ := resources.NewGovernor(domain.Resources{CPUMillis: 100, MemoryBytes: 1 << 20, Connections: 2, Streams: 2})
	store := runtime.NewMemoryStore()
	engine, err := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	if err != nil {
		t.Fatal(err)
	}
	circuits := &recordingCircuitController{}
	client, err := NewClient(ClientConfig{Address: listener.Addr().String(), TLSConfig: clientTLS, PrivateKey: privateKey, Identity: identity,
		SoftwareVersion: "test", TotalResources: governor.Snapshot().Capacity, Engine: engine, Governor: governor, Store: store,
		CircuitEndpoint: "127.0.0.1:9101", Circuits: circuits, ReconnectMinimum: 10 * time.Millisecond, ReconnectMaximum: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()
	waitFor(t, 2*time.Second, func() bool {
		observation, ok := orchestratorRegistry.Observation(identity.WorkerID)
		return ok && observation.CircuitEndpoint == "127.0.0.1:9101"
	})
	if observation, _ := orchestratorRegistry.Observation(identity.WorkerID); !bytes.Equal(observation.NodePublicKey, publicKey) {
		t.Fatal("the observation does not keep the node key the session proved")
	}

	foreignPublic, _, _ := ed25519.GenerateKey(rand.Reader)
	token, _ := circuit.NewToken()
	plan := circuit.Plan{CircuitID: "xch_cross", WorkloadID: "xch_cross", PlanVersion: 3<<32 | 0xFFFFFFFF, Token: token,
		ExpiresAt: time.Now().Add(time.Hour), Peers: []circuit.Peer{
			{WorkerID: "worker-foreign", NodeID: NodeID(foreignPublic), Endpoint: "198.51.100.9:7443"},
			{WorkerID: identity.WorkerID, NodeID: identity.NodeID, Endpoint: "127.0.0.1:9101"},
		}}
	if err := orchestrator.UpsertCircuit(ctx, plan); err == nil || !strings.Contains(err.Error(), "no active WCP session") {
		t.Fatalf("UpsertCircuit with a peer of another orchestrator: %v", err)
	}
	if err := orchestrator.UpsertCrossCircuit(ctx, plan, nil); err == nil {
		t.Fatal("a cross circuit without foreign peers is accepted")
	}
	connected := plan
	connected.Peers = []circuit.Peer{plan.Peers[0], plan.Peers[1]}
	if err := orchestrator.UpsertCrossCircuit(ctx, connected, []string{"worker-foreign", identity.WorkerID}); err == nil ||
		!strings.Contains(err.Error(), "connected to this Orchestrator") {
		t.Fatalf("a connected Worker named as a foreign peer: %v", err)
	}

	moved := plan
	moved.CircuitID, moved.WorkloadID = "xch_moved", "xch_moved"
	moved.Peers = []circuit.Peer{plan.Peers[1], {WorkerID: "worker-idle", NodeID: NodeID(idlePublic), Endpoint: "198.51.100.10:7443"}}
	if err := orchestrator.UpsertCrossCircuit(ctx, moved, []string{"worker-idle"}); err != nil {
		t.Fatalf("a member that moved away named as a foreign peer: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return circuits.planCount() == 1 })
	circuits.mu.Lock()
	circuits.plans = nil
	circuits.mu.Unlock()
	if err := orchestrator.UpsertCrossCircuit(ctx, plan, []string{"worker-foreign"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return circuits.planCount() == 1 })
	circuits.mu.Lock()
	received := circuits.plans[0]
	circuits.mu.Unlock()
	if received.Token != token || received.PlanVersion != plan.PlanVersion || len(received.Peers) != 2 {
		t.Fatalf("the Worker received %+v", received)
	}

	again := plan
	again.ExpiresAt = plan.ExpiresAt.Add(time.Minute)
	if err := orchestrator.UpsertCrossCircuit(ctx, again, []string{"worker-foreign"}); err != nil {
		t.Fatalf("the same cross plan again: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return circuits.planCount() == 2 })

	relayed := plan
	relayed.ExpiresAt = plan.ExpiresAt.Add(2 * time.Minute)
	nodes := [2]string{plan.Peers[0].NodeID, plan.Peers[1].NodeID}
	if nodes[1] < nodes[0] {
		nodes = [2]string{nodes[1], nodes[0]}
	}
	relayed.Relays = []circuit.PlanRelay{{RelayID: "rl_cross", Nodes: nodes, URL: "https://203.0.113.10:7443/v1/run-relays/rl_cross",
		CertSHA256: strings.Repeat("d", 64), Tokens: map[string]string{identity.NodeID: strings.Repeat("a", 43)}}}
	if err := orchestrator.UpsertCrossCircuit(ctx, relayed, []string{"worker-foreign"}); err != nil {
		t.Fatalf("the same cross plan with a relay: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return circuits.planCount() == 3 })
	circuits.mu.Lock()
	withRelay := circuits.plans[2]
	circuits.plans = circuits.plans[:2]
	circuits.mu.Unlock()
	if len(withRelay.Relays) != 1 || !withRelay.ExpiresAt.Equal(received.ExpiresAt) || withRelay.PlanVersion != plan.PlanVersion {
		t.Fatalf("the plan with its relay: %+v", withRelay)
	}
	other, _ := circuit.NewToken()
	again.Token = other
	if err := orchestrator.UpsertCrossCircuit(ctx, again, []string{"worker-foreign"}); err == nil {
		t.Fatal("another token at the circuit's version is accepted")
	}

	next := plan
	next.PlanVersion = 4 << 32
	if err := orchestrator.UpsertCrossCircuit(ctx, next, []string{"worker-foreign"}); err != nil {
		t.Fatalf("the same plan at a higher version: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return circuits.planCount() == 3 })
	circuits.mu.Lock()
	received = circuits.plans[2]
	circuits.mu.Unlock()
	if received.PlanVersion != next.PlanVersion || received.Token != token {
		t.Fatalf("the Worker received %+v", received)
	}
}
