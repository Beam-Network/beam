package circuit

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestWorkerCircuitCarriesDirectAuthenticatedTrafficAndRevokes(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-a")
	identityB, keyB := testIdentity(t, "worker-b")
	tableAPath := filepath.Join(t.TempDir(), "a.json")
	tableA, err := OpenTable(tableAPath, identityA)
	if err != nil {
		t.Fatal(err)
	}
	tableBPath := filepath.Join(t.TempDir(), "b.json")
	tableB, err := OpenTable(tableBPath, identityB)
	if err != nil {
		t.Fatal(err)
	}
	serviceA, err := NewService(identityA, keyA, tableA)
	if err != nil {
		t.Fatal(err)
	}
	serviceB, err := NewService(identityB, keyB, tableB)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpointA, err := serviceA.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpointB, err := serviceB.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	token, _ := NewToken()
	plan := Plan{
		CircuitID: "circuit-1", WorkloadID: "workload-1", PlanVersion: 1,
		Token: token, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute),
		Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA, Roles: []string{"source"}},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID, Endpoint: endpointB, Roles: []string{"destination"}},
		},
	}
	if err := serviceA.Upsert(plan); err != nil {
		t.Fatal(err)
	}
	if err := serviceB.Upsert(plan); err != nil {
		t.Fatal(err)
	}

	acceptContext, cancelAccept := context.WithTimeout(ctx, 2*time.Second)
	defer cancelAccept()
	acceptedChannel := make(chan *Conn, 1)
	acceptErrors := make(chan error, 1)
	go func() {
		connection, err := serviceB.Accept(acceptContext)
		acceptedChannel <- connection
		acceptErrors <- err
	}()
	outgoing, err := serviceA.Dial(ctx, plan.CircuitID, identityB.NodeID, OpenRequest{
		ChannelID: "channel-1", Protocol: "beam.test", Metadata: map[string]string{"purpose": "integration"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer outgoing.Close()
	incoming := <-acceptedChannel
	if err := <-acceptErrors; err != nil {
		t.Fatal(err)
	}
	defer incoming.Close()
	if incoming.Peer.NodeID != identityA.NodeID || incoming.CircuitID != plan.CircuitID || incoming.Protocol != "beam.test" {
		t.Fatalf("unexpected authenticated circuit: %+v", incoming)
	}
	if _, err := outgoing.Write([]byte("worker-to-worker")); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, len("worker-to-worker"))
	if _, err := io.ReadFull(incoming, buffer); err != nil {
		t.Fatal(err)
	}
	if string(buffer) != "worker-to-worker" {
		t.Fatalf("payload=%q", buffer)
	}

	updated := plan
	updated.PlanVersion = 2
	updated.Token, _ = NewToken()
	if err := serviceA.Upsert(updated); err != nil {
		t.Fatal(err)
	}
	_ = outgoing.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := outgoing.Read(make([]byte, 1)); err == nil {
		t.Fatal("old-version circuit remained open after plan update")
	}
	if err := serviceA.Revoke(Revocation{CircuitID: plan.CircuitID, PlanVersion: 3, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := tableA.Plan(plan.CircuitID); ok {
		t.Fatal("revoked circuit remained in table")
	}
	reopened, err := OpenTable(tableAPath, identityA)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Plan(plan.CircuitID); ok {
		t.Fatal("revocation was not persisted")
	}
}

func TestCircuitRejectsMismatchedCircuitSecret(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-a")
	identityB, keyB := testIdentity(t, "worker-b")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	tableB, _ := OpenTable(filepath.Join(t.TempDir(), "b.json"), identityB)
	serviceA, _ := NewService(identityA, keyA, tableA)
	serviceB, _ := NewService(identityB, keyB, tableB)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpointA, _ := serviceA.Listen(ctx, "127.0.0.1:0")
	endpointB, _ := serviceB.Listen(ctx, "127.0.0.1:0")
	tokenA, _ := NewToken()
	tokenB, _ := NewToken()
	base := Plan{CircuitID: "circuit-secret", WorkloadID: "work", PlanVersion: 1,
		ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID, Endpoint: endpointB},
		}}
	planA := base
	planA.Token = tokenA
	planB := base
	planB.Token = tokenB
	_ = serviceA.Upsert(planA)
	_ = serviceB.Upsert(planB)
	if connection, err := serviceA.Dial(ctx, base.CircuitID, identityB.NodeID, OpenRequest{Protocol: "test"}); err == nil {
		connection.Close()
		t.Fatal("circuit accepted a mismatched circuit secret")
	}
}

func TestCircuitMultiplexesStreamsAndFailsOverEndpoint(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-a")
	identityB, keyB := testIdentity(t, "worker-b")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	tableB, _ := OpenTable(filepath.Join(t.TempDir(), "b.json"), identityB)
	serviceA, _ := NewService(identityA, keyA, tableA)
	serviceB, _ := NewService(identityB, keyB, tableB)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpointA, _ := serviceA.Listen(ctx, "127.0.0.1:0")
	endpointB, _ := serviceB.Listen(ctx, "127.0.0.1:0")
	token, _ := NewToken()
	plan := Plan{CircuitID: "circuit-mux", WorkloadID: "workload-mux", PlanVersion: 1,
		Token: token, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID, Endpoint: "127.0.0.1:1", StandbyEndpoints: []string{endpointB}},
		}}
	if err := serviceA.Upsert(plan); err != nil {
		t.Fatal(err)
	}

	planB := plan
	planB.Peers = append([]Peer(nil), plan.Peers...)
	planB.Peers[1] = clonePeer(plan.Peers[1])
	planB.Peers[1].Endpoint = endpointB
	planB.Peers[1].StandbyEndpoints = nil
	if err := serviceB.Upsert(planB); err != nil {
		t.Fatal(err)
	}

	for index := 0; index < 2; index++ {
		accepted := make(chan *Conn, 1)
		go func() {
			connection, _ := serviceB.AcceptFor(ctx, "beam.test/mux", plan.WorkloadID)
			accepted <- connection
		}()
		outgoing, err := serviceA.Dial(ctx, plan.CircuitID, identityB.NodeID, OpenRequest{Protocol: "beam.test/mux"})
		if err != nil {
			t.Fatal(err)
		}
		incoming := <-accepted
		if incoming == nil {
			t.Fatal("multiplexed stream was not delivered")
		}
		_ = outgoing.Close()
		_ = incoming.Close()
	}
	serviceA.sessionMu.Lock()
	sessionCount := len(serviceA.sessions)
	serviceA.sessionMu.Unlock()
	if sessionCount != 1 {
		t.Fatalf("physical sessions=%d, want 1", sessionCount)
	}
	accepted := make(chan *Conn, 1)
	go func() {
		connection, _ := serviceB.AcceptFor(ctx, "beam.test/failover", plan.WorkloadID)
		accepted <- connection
	}()
	outgoing, err := serviceA.DialWithFailover(ctx, plan.CircuitID, "node_unavailable", []string{identityB.NodeID}, OpenRequest{Protocol: "beam.test/failover"})
	if err != nil {
		t.Fatal(err)
	}
	incoming := <-accepted
	if incoming == nil || outgoing.Peer.NodeID != identityB.NodeID {
		t.Fatal("standby peer was not promoted")
	}
	_ = outgoing.Close()
	_ = incoming.Close()
}

func testIdentity(t *testing.T, workerID string) (domain.Identity, ed25519.PrivateKey) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Identity{WorkerID: workerID, OrchestratorID: "orchestrator-1", NodeID: NodeID(publicKey)}, privateKey
}
