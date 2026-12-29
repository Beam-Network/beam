//go:build unix

package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func TestTwoHomeWorkersExchangeThroughARelayWorker(t *testing.T) {
	server := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })

	type home struct {
		identity domain.Identity
		service  *circuit.Service
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	homes := []home{}
	for _, name := range []string{"worker-home-a", "worker-home-b"} {
		public, key, _ := ed25519.GenerateKey(rand.Reader)
		identity := domain.Identity{WorkerID: name, NodeID: circuit.NodeID(public)}
		table, err := circuit.OpenTable(filepath.Join(t.TempDir(), name+".json"), identity)
		if err != nil {
			t.Fatal(err)
		}
		service, err := circuit.NewService(identity, key, table)
		if err != nil {
			t.Fatal(err)
		}
		service.Start(ctx)
		homes = append(homes, home{identity, service})
	}

	tokens := map[string]string{"seat_a": computetest.TLSToken(t), "seat_b": computetest.TLSToken(t)}
	relay := runseat.Relay{RunID: "drun_r3", RelayID: "rl_0123456789abcdef0123456789abcdef", ExpiresAt: time.Now().Add(time.Hour), Agents: []runseat.RelayAgent{
		{AgentID: "seat_a", TicketSHA256: computetest.TLSDigest(tokens["seat_a"]), ExpiresAt: time.Now().Add(time.Hour)},
		{AgentID: "seat_b", TicketSHA256: computetest.TLSDigest(tokens["seat_b"]), ExpiresAt: time.Now().Add(time.Hour)},
	}}
	payload, _ := json.Marshal(relay)
	spec := domain.Spec{Kind: domain.KindRunRelay, Payload: payload}
	handler := NewRelayHandler(server)
	var mu sync.Mutex
	var runtime runcontrol.SeatEndpoint
	usage := runseat.RelayUsageReport{}
	relayCtx, stopRelay := context.WithCancel(workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.Unmarshal([]byte(outputs[runseat.RelayProgressRuntime]), &runtime)
		_ = json.Unmarshal([]byte(outputs[runseat.RelayUsage]), &usage)
	}))
	results := make(chan domain.Result, 1)
	go func() {
		result, _ := handler.Execute(relayCtx, spec)
		results <- result
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		ready := runtime.BaseURL != ""
		mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the relay reported no endpoint")
		}
		time.Sleep(20 * time.Millisecond)
	}

	a, b := homes[0], homes[1]
	nodes := [2]string{a.identity.NodeID, b.identity.NodeID}
	if nodes[1] < nodes[0] {
		nodes = [2]string{nodes[1], nodes[0]}
	}
	mu.Lock()
	planRelay := circuit.PlanRelay{RelayID: relay.RelayID, Nodes: nodes, URL: strings.TrimRight(runtime.BaseURL, "/") + "/v1/" + runseat.RelayMountPath + "/" + relay.RelayID,
		CertSHA256: runtime.TLSCertificateSHA256, Tokens: map[string]string{a.identity.NodeID: tokens["seat_a"], b.identity.NodeID: tokens["seat_b"]}}
	mu.Unlock()
	token, _ := circuit.NewToken()
	plan := circuit.Plan{CircuitID: "xch_r3", WorkloadID: "xch_r3", PlanVersion: 1, Token: token, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		Peers:  []circuit.Peer{{WorkerID: a.identity.WorkerID, NodeID: a.identity.NodeID}, {WorkerID: b.identity.WorkerID, NodeID: b.identity.NodeID}},
		Relays: []circuit.PlanRelay{planRelay}}
	for _, worker := range homes {
		if err := worker.service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}

	file := make([]byte, 256<<10)
	_, _ = rand.Read(file)
	send := func(from, to home, protocol string) {
		t.Helper()
		accepted := make(chan *circuit.Conn, 1)
		go func() {
			conn, _ := to.service.AcceptFor(ctx, protocol, plan.WorkloadID)
			accepted <- conn
		}()
		dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
		defer dialCancel()
		outgoing, err := from.service.Dial(dialCtx, plan.CircuitID, to.identity.NodeID, circuit.OpenRequest{Protocol: protocol})
		if err != nil {
			t.Fatalf("%s: %v", protocol, err)
		}
		incoming := <-accepted
		if incoming == nil {
			t.Fatalf("%s: no stream", protocol)
		}
		go func() {
			_, _ = outgoing.Write(file)
			_ = outgoing.Close()
		}()
		received, err := io.ReadAll(incoming)
		if err != nil || !bytes.Equal(received, file) {
			t.Fatalf("%s: received %d bytes (%v)", protocol, len(received), err)
		}
		_ = incoming.Close()
	}
	send(a, b, "beam.test/a-to-b")
	send(b, a, "beam.test/b-to-a")

	cancel()
	stopRelay()
	result := <-results
	var final runseat.RelayUsageReport
	if err := json.Unmarshal([]byte(result.Outputs[runseat.RelayUsage]), &final); err != nil {
		t.Fatalf("the relay's result has no usage: %v (%v)", err, result.Outputs)
	}
	if final.StartedAt.IsZero() || final.Bytes[0] < int64(len(file)) || final.Bytes[1] < int64(len(file)) {
		t.Fatalf("usage %+v: want each direction to carry at least one file (%d bytes)", final, len(file))
	}
}
