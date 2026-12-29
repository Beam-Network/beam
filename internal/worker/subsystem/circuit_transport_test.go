package subsystem

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestCircuitTransportBridgesUpgradedWorkerConnection(t *testing.T) {
	descriptor, _ := json.Marshal(map[string]any{
		"circuit_id": "circuit-1", "workload_id": "work-1",
		"peer":       circuit.Peer{WorkerID: "worker-2", NodeID: "node-2"},
		"channel_id": "channel-1", "protocol": "beam-transfer-distribute/1",
		"metadata": map[string]string{"transfer_id": "transfer-1"},
	})
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer secret" || request.URL.Query().Get("peer_node_id") != "node-2" {
			t.Errorf("unexpected bridge request: %s %+v", request.URL.String(), request.Header)
		}
		connection, buffer, err := response.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer connection.Close()
		_, _ = fmt.Fprintf(buffer, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: beam-circuit\r\nX-Beam-Circuit: %s\r\n\r\npayload", base64.RawURLEncoding.EncodeToString(descriptor))
		_ = buffer.Flush()
	}))
	defer server.Close()
	transport, err := newCircuitTransport(strings.TrimPrefix(server.URL, "http://"), "secret")
	if err != nil {
		t.Fatal(err)
	}
	connection, err := transport.Dial(context.Background(), "circuit-1", "node-2", circuit.OpenRequest{Protocol: "beam-transfer-distribute/1"})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	data, err := io.ReadAll(bufio.NewReader(connection))
	if err != nil || string(data) != "payload" || connection.WorkloadID != "work-1" || connection.Peer.NodeID != "node-2" {
		t.Fatalf("data=%q connection=%+v err=%v", data, connection, err)
	}
}

func TestCircuitTransportAsksTheLinkRule(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: circuit.NodeID(publicKey)}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	workerServer, err := server.New(identity, nil, engine, governor, store, "secret")
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(workerServer.Handler())
	defer httpServer.Close()
	transport, err := NewCircuitTransport(strings.TrimPrefix(httpServer.URL, "http://"), "secret")
	if err != nil {
		t.Fatal(err)
	}

	if _, known := transport.LinkRule("circuit-1", "node-2"); known {
		t.Fatal("a node without circuits answered a link rule")
	}
	table, err := circuit.OpenTable(filepath.Join(t.TempDir(), "circuits.json"), identity)
	if err != nil {
		t.Fatal(err)
	}
	service, err := circuit.NewService(identity, privateKey, table)
	if err != nil {
		t.Fatal(err)
	}
	token, err := circuit.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Upsert(circuit.Plan{CircuitID: "circuit-1", WorkloadID: "work", PlanVersion: 1, Token: token,
		ExpiresAt: time.Now().Add(time.Minute), Peers: []circuit.Peer{
			{WorkerID: identity.WorkerID, NodeID: identity.NodeID, Endpoint: "127.0.0.1:9001"},
			{WorkerID: "worker-2", NodeID: "node-2"},
			{WorkerID: "worker-3", NodeID: "node-3", Endpoint: "127.0.0.1:9003"},
		}}); err != nil {
		t.Fatal(err)
	}
	workerServer.AttachCircuits(service)
	for _, peer := range []string{"node-2", "node-3"} {
		want, wantKnown := service.LinkRule("circuit-1", peer)
		got, known := transport.LinkRule("circuit-1", peer)
		if got != want || known != wantKnown || !known {
			t.Fatalf("link rule with %s: %v %v, want %v %v", peer, got, known, want, wantKnown)
		}
	}
	if rule, _ := transport.LinkRule("circuit-1", "node-2"); rule != circuit.LinkWait {
		t.Fatalf("a dial_only peer dials this Worker: got %v", rule)
	}
	if _, known := transport.LinkRule("circuit-unknown", "node-2"); known {
		t.Fatal("a plan the node does not hold is not known")
	}
	if _, known := transport.LinkRule("circuit-1", "node-9"); known {
		t.Fatal("a peer the plan does not name is not known")
	}
	wrong, err := NewCircuitTransport(strings.TrimPrefix(httpServer.URL, "http://"), "wrong")
	if err != nil {
		t.Fatal(err)
	}
	if _, known := wrong.LinkRule("circuit-1", "node-2"); known {
		t.Fatal("the control API answered a wrong token")
	}
}

func TestCircuitTransportKeepsKnownLinkRules(t *testing.T) {
	var asked atomic.Int32
	known := atomic.Bool{}
	node := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		asked.Add(1)
		_ = json.NewEncoder(response).Encode(server.LinkRuleReply{Rule: server.LinkRuleWait, Known: known.Load()})
	}))
	defer node.Close()
	transport, err := NewCircuitTransport(strings.TrimPrefix(node.URL, "http://"), "secret")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, ok := transport.LinkRule("circuit-1", "node-2"); ok {
			t.Fatal("an unknown rule was reported known")
		}
	}
	if asked.Load() != 3 {
		t.Fatalf("an unknown rule is asked again: %d requests", asked.Load())
	}
	known.Store(true)
	for range 5 {
		if rule, ok := transport.LinkRule("circuit-1", "node-2"); !ok || rule != circuit.LinkWait {
			t.Fatalf("rule %v %v", rule, ok)
		}
	}
	if asked.Load() != 4 {
		t.Fatalf("a known rule is kept: %d requests, want 4", asked.Load())
	}
	transport.knownMu.Lock()
	for key, kept := range transport.known {
		kept.at = kept.at.Add(-2 * linkRuleTTL)
		transport.known[key] = kept
	}
	transport.knownMu.Unlock()
	_, _ = transport.LinkRule("circuit-1", "node-2")
	if asked.Load() != 5 {
		t.Fatalf("a rule older than its TTL is asked again: %d requests", asked.Load())
	}
}
