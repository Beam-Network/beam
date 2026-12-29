package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type handler struct{}

func (handler) Kind() domain.Kind          { return domain.KindActionExecute }
func (handler) Validate(domain.Spec) error { return nil }
func (handler) Execute(context.Context, domain.Spec) (domain.Result, error) {
	return domain.Result{}, nil
}

func TestCircuitListNeverExposesCircuitToken(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: circuit.NodeID(publicKey)}
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	workerServer, err := New(identity, nil, engine, governor, store, "secret")
	if err != nil {
		t.Fatal(err)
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
	plan := circuit.Plan{
		CircuitID: "circuit-secret", WorkloadID: "work", PlanVersion: 1, Token: token,
		ExpiresAt: time.Now().Add(time.Minute), Peers: []circuit.Peer{
			{WorkerID: identity.WorkerID, NodeID: identity.NodeID, Endpoint: "127.0.0.1:9001"},
			{WorkerID: "worker-2", NodeID: "node-2", Endpoint: "127.0.0.1:9002"},
		},
	}
	if err := service.Upsert(plan); err != nil {
		t.Fatal(err)
	}
	workerServer.AttachCircuits(service)
	httpServer := httptest.NewServer(workerServer.Handler())
	defer httpServer.Close()
	request, _ := http.NewRequest(http.MethodGet, httpServer.URL+"/v1/circuits", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || bytes.Contains(body, []byte(token)) || bytes.Contains(body, []byte(`"token"`)) {
		t.Fatalf("status=%d body=%s", response.StatusCode, body)
	}
}

func TestOwnerAPIUpgradesBidirectionalCircuitStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	identities := make([]domain.Identity, 2)
	keys := make([]ed25519.PrivateKey, 2)
	services := make([]*circuit.Service, 2)
	endpoints := make([]string, 2)
	for index := range identities {
		publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		identities[index] = domain.Identity{
			WorkerID: fmt.Sprintf("worker-%d", index+1), OrchestratorID: "orchestrator-1", NodeID: circuit.NodeID(publicKey),
		}
		keys[index] = privateKey
		table, err := circuit.OpenTable(filepath.Join(t.TempDir(), fmt.Sprintf("circuits-%d.json", index)), identities[index])
		if err != nil {
			t.Fatal(err)
		}
		services[index], err = circuit.NewService(identities[index], keys[index], table)
		if err != nil {
			t.Fatal(err)
		}
		endpoints[index], err = services[index].Listen(ctx, "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
	}
	token, _ := circuit.NewToken()
	plan := circuit.Plan{
		CircuitID: "circuit-upgrade", WorkloadID: "work-upgrade", PlanVersion: 1, Token: token,
		ExpiresAt: time.Now().Add(time.Minute), Peers: []circuit.Peer{
			{WorkerID: identities[0].WorkerID, NodeID: identities[0].NodeID, Endpoint: endpoints[0]},
			{WorkerID: identities[1].WorkerID, NodeID: identities[1].NodeID, Endpoint: endpoints[1]},
		},
	}
	owners := make([]*httptest.Server, 2)
	for index := range services {
		if err := services[index].Upsert(plan); err != nil {
			t.Fatal(err)
		}
		governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
		store := runtime.NewMemoryStore()
		engine, _ := runtime.NewEngine(identities[index].WorkerID, nil, runtime.NewRegistry(), governor, store)
		owner, err := New(identities[index], nil, engine, governor, store, "secret")
		if err != nil {
			t.Fatal(err)
		}
		owner.AttachCircuits(services[index])
		owners[index] = httptest.NewServer(owner.Handler())
		defer owners[index].Close()
	}

	type upgradeResult struct {
		connection net.Conn
		reader     *bufio.Reader
		err        error
	}
	accepted := make(chan upgradeResult, 1)
	go func() {
		connection, reader, err := openOwnerUpgrade(owners[1].URL, "/v1/circuits/accept")
		accepted <- upgradeResult{connection: connection, reader: reader, err: err}
	}()
	query := url.Values{
		"circuit_id": {plan.CircuitID}, "peer_node_id": {identities[1].NodeID},
		"protocol": {"beam.test"}, "channel_id": {"channel-1"},
	}
	outgoing, outgoingReader, err := openOwnerUpgrade(owners[0].URL, "/v1/circuits/dial?"+query.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer outgoing.Close()
	incoming := <-accepted
	if incoming.err != nil {
		t.Fatal(incoming.err)
	}
	defer incoming.connection.Close()
	_ = outgoing.SetDeadline(time.Now().Add(2 * time.Second))
	_ = incoming.connection.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := outgoing.Write([]byte("worker-a")); err != nil {
		t.Fatal(err)
	}
	fromA := make([]byte, len("worker-a"))
	if _, err := io.ReadFull(incoming.reader, fromA); err != nil || string(fromA) != "worker-a" {
		t.Fatalf("incoming payload=%q err=%v", fromA, err)
	}
	if _, err := incoming.connection.Write([]byte("worker-b")); err != nil {
		t.Fatal(err)
	}
	fromB := make([]byte, len("worker-b"))
	if _, err := io.ReadFull(outgoingReader, fromB); err != nil || string(fromB) != "worker-b" {
		t.Fatalf("outgoing payload=%q err=%v", fromB, err)
	}
}

func openOwnerUpgrade(serverURL, path string) (net.Conn, *bufio.Reader, error) {
	parsed, err := url.Parse(serverURL)
	if err != nil {
		return nil, nil, err
	}
	connection, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		return nil, nil, err
	}
	if _, err := fmt.Fprintf(connection, "POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer secret\r\nContent-Length: 0\r\n\r\n", path, parsed.Host); err != nil {
		connection.Close()
		return nil, nil, err
	}
	reader := bufio.NewReader(connection)
	status, err := reader.ReadString('\n')
	if err != nil {
		connection.Close()
		return nil, nil, err
	}
	if status != "HTTP/1.1 101 Switching Protocols\r\n" {
		connection.Close()
		return nil, nil, fmt.Errorf("unexpected upgrade response %q", status)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			connection.Close()
			return nil, nil, err
		}
		if line == "\r\n" {
			return connection, reader, nil
		}
	}
}

func TestServerOfferRequiresCanonicalWorkerID(t *testing.T) {
	registry := runtime.NewRegistry()
	_ = registry.Register(handler{})
	governor, _ := resources.NewGovernor(domain.Resources{MemoryBytes: 1024})
	store := runtime.NewMemoryStore()
	engine, _ := runtime.NewEngine("worker-1", []string{"action.execute"}, registry, governor, store)
	server, _ := New(domain.Identity{WorkerID: "worker-1"}, []string{"action.execute"}, engine, governor, store, "secret")
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	spec := domain.Spec{
		WorkloadID: "work", AttemptID: "attempt", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindActionExecute, Class: domain.ClassJob,
		RequiredCapabilities: []string{"action.execute"}, Resources: domain.Resources{MemoryBytes: 10},
		Lease: domain.Lease{OfferExpiresAt: time.Now().Add(time.Minute)}, Payload: json.RawMessage(`{}`),
	}
	body, _ := json.Marshal(spec)
	request, _ := http.NewRequest(http.MethodPost, httpServer.URL+"/v1/workloads/offers", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer secret")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", response.StatusCode)
	}
}
