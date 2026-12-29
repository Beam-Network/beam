package wcp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"slices"
	"sync"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestClientCapabilitiesFollowItsFunctionAndChangeSignal(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	orchestratorRegistry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1"})
	if err != nil {
		t.Fatal(err)
	}
	publicKey, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: NodeID(publicKey), InstanceID: "instance-1"}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{
		OrchestratorID: "orchestrator-1", WorkerID: identity.WorkerID, NodeID: identity.NodeID, Status: "active",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	orchestrator, err := NewServer("orchestrator-1", orchestratorRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = orchestrator.Serve(ctx, listener) }()

	capacity := domain.Resources{CPUMillis: 1000, MemoryBytes: 64 << 20, Connections: 10, Streams: 10}
	governor, _ := resources.NewGovernor(capacity)
	store := runtime.NewMemoryStore()
	all := []string{"transfer.multipart", "room.media", "room.media.sfu.v2"}
	engine, err := runtime.NewEngine(identity.WorkerID, all, runtime.NewRegistry(), governor, store)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	advertised := all
	changed := make(chan struct{}, 1)
	setAdvertised := func(capabilities []string) {
		mu.Lock()
		advertised = capabilities
		mu.Unlock()
		changed <- struct{}{}
	}
	client, err := NewClient(ClientConfig{
		Address: listener.Addr().String(), TLSConfig: clientTLS, PrivateKey: privateKey,
		Identity: identity, SoftwareVersion: "test", Capabilities: all,
		CapabilitiesFunc: func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(advertised)
		},
		CapabilitiesChanged: changed,
		TotalResources:      capacity, Engine: engine, Governor: governor, Store: store,
		ReconnectMinimum: 10 * time.Millisecond, ReconnectMaximum: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()
	observed := func(want []string) func() bool {
		return func() bool {
			observation, ok := orchestratorRegistry.Observation(identity.WorkerID)
			got := slices.Clone(observation.Capabilities)
			slices.Sort(got)
			sorted := slices.Clone(want)
			slices.Sort(sorted)
			return ok && slices.Equal(got, sorted)
		}
	}
	waitFor(t, 2*time.Second, observed(all))
	setAdvertised([]string{"transfer.multipart"})
	waitFor(t, 2*time.Second, observed([]string{"transfer.multipart"}))
	setAdvertised(all)
	waitFor(t, 2*time.Second, observed(all))
}
