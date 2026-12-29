package circuit

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type spliceRelay struct {
	server  *httptest.Server
	tokens  [2]string
	mu      sync.Mutex
	waiting net.Conn
	copied  atomic.Int64
}

func newSpliceRelay(t *testing.T) *spliceRelay {
	t.Helper()
	relay := &spliceRelay{}
	for index := range relay.tokens {
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		relay.tokens[index] = base64.RawURLEncoding.EncodeToString(raw)
	}
	relay.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Header.Get("Upgrade") != RelayUpgrade || (token != relay.tokens[0] && token != relay.tokens[1]) {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + RelayUpgrade + "\r\n\r\n"))
		relay.mu.Lock()
		other := relay.waiting
		if other == nil {
			relay.waiting = conn
			relay.mu.Unlock()
			return
		}
		relay.waiting = nil
		relay.mu.Unlock()
		go relay.copy(conn, other)
		go relay.copy(other, conn)
	}))
	t.Cleanup(relay.server.Close)
	return relay
}

func (r *spliceRelay) copy(to, from net.Conn) {
	n, _ := io.Copy(to, from)
	r.copied.Add(n)
	_ = to.Close()
}

func (r *spliceRelay) planRelay(relayID string, a, b string) PlanRelay {
	sum := sha256.Sum256(r.server.Certificate().Raw)
	nodes := [2]string{a, b}
	tokens := map[string]string{a: r.tokens[0], b: r.tokens[1]}
	if b < a {
		nodes = [2]string{b, a}
	}
	return PlanRelay{RelayID: relayID, Nodes: nodes, URL: r.server.URL + "/v1/run-relays/" + relayID, CertSHA256: hex.EncodeToString(sum[:]), Tokens: tokens}
}

func TestTwoDialOnlyWorkersLinkThroughARelay(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-home-a")
	identityB, keyB := testIdentity(t, "worker-home-b")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	tableB, _ := OpenTable(filepath.Join(t.TempDir(), "b.json"), identityB)
	serviceA, _ := NewService(identityA, keyA, tableA)
	serviceB, _ := NewService(identityB, keyB, tableB)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serviceA.Start(ctx)
	serviceB.Start(ctx)
	relay := newSpliceRelay(t)
	token, _ := NewToken()
	plan := Plan{CircuitID: "circuit-relayed", WorkloadID: "workload-relayed", PlanVersion: 1, Token: token,
		IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID},
		}, Relays: []PlanRelay{relay.planRelay("rl_pair", identityA.NodeID, identityB.NodeID)}}
	for _, service := range []*Service{serviceA, serviceB} {
		if err := service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}
	lower, higher := serviceA, serviceB
	lowerNode, higherNode := identityA.NodeID, identityB.NodeID
	if higherNode < lowerNode {
		lower, higher, lowerNode, higherNode = serviceB, serviceA, identityB.NodeID, identityA.NodeID
	}
	if rule, known := lower.LinkRule(plan.CircuitID, higherNode); !known || rule != LinkDial {
		t.Fatalf("the lower node's rule: %v %t", rule, known)
	}
	if rule, _ := higher.LinkRule(plan.CircuitID, lowerNode); rule != LinkWait {
		t.Fatalf("the higher node's rule: %v", rule)
	}

	file := make([]byte, 512<<10)
	_, _ = rand.Read(file)
	send := func(from, to *Service, toNode, protocol string) {
		t.Helper()
		accepted := make(chan *Conn, 1)
		go func() {
			connection, _ := to.AcceptFor(ctx, protocol, plan.WorkloadID)
			accepted <- connection
		}()
		dialContext, dialCancel := context.WithTimeout(ctx, 30*time.Second)
		defer dialCancel()
		outgoing, err := from.Dial(dialContext, plan.CircuitID, toNode, OpenRequest{Protocol: protocol})
		if err != nil {
			t.Fatalf("%s: %v", protocol, err)
		}
		incoming := <-accepted
		if incoming == nil {
			t.Fatalf("%s: no stream delivered", protocol)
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
	send(lower, higher, higherNode, "beam.test/to-higher")
	send(higher, lower, lowerNode, "beam.test/to-lower")

	for _, service := range []*Service{serviceA, serviceB} {
		service.sessionMu.Lock()
		count := len(service.sessions)
		var initiator string
		for _, session := range service.sessions {
			initiator = session.initiator
		}
		service.sessionMu.Unlock()
		if count != 1 || initiator != lowerNode {
			t.Fatalf("sessions %d, initiator %s; want one, opened by %s", count, initiator, lowerNode)
		}
	}
	cancel()
	time.Sleep(200 * time.Millisecond)
	if relay.copied.Load() < 2*int64(len(file)) {
		t.Fatalf("the relay copied %d bytes, want at least the two files", relay.copied.Load())
	}
}

func TestPlanRelayValidation(t *testing.T) {
	token, _ := NewToken()
	tokenA := strings.Repeat("a", 43)
	plan := Plan{CircuitID: "c", WorkloadID: "c", PlanVersion: 1, Token: token, ExpiresAt: time.Now().Add(time.Minute),
		Peers: []Peer{{WorkerID: "wa", NodeID: "node_a"}, {WorkerID: "wb", NodeID: "node_b"}},
		Relays: []PlanRelay{{RelayID: "rl_x", Nodes: [2]string{"node_a", "node_b"}, URL: "https://203.0.113.10:7443/v1/run-relays/rl_x",
			CertSHA256: strings.Repeat("d", 64), Tokens: map[string]string{"node_a": tokenA, "node_b": strings.Repeat("b", 43)}}}}
	if err := plan.Validate(time.Now()); err != nil {
		t.Fatalf("a relayed pair: %v", err)
	}

	oneSided := plan
	oneSided.Relays = []PlanRelay{plan.Relays[0]}
	oneSided.Relays[0].Tokens = map[string]string{"node_a": tokenA}
	if err := oneSided.Validate(time.Now()); err != nil {
		t.Fatalf("a relay with one end's token: %v", err)
	}
	if _, ok := oneSided.Relay("node_a", "node_b"); !ok {
		t.Fatal("the end holding its token does not see the relay")
	}
	if _, ok := oneSided.Relay("node_b", "node_a"); ok {
		t.Fatal("the end without its token sees the relay")
	}
	for name, change := range map[string]func(*Plan){
		"out of order": func(p *Plan) { p.Relays[0].Nodes = [2]string{"node_b", "node_a"} },
		"not a peer":   func(p *Plan) { p.Relays[0].Nodes[1] = "node_c" },
		"no token":     func(p *Plan) { p.Relays[0].Tokens = map[string]string{} },
		"a stranger's": func(p *Plan) { p.Relays[0].Tokens["node_c"] = strings.Repeat("c", 43) },
		"a bad token":  func(p *Plan) { p.Relays[0].Tokens["node_b"] = "short" },
		"http":         func(p *Plan) { p.Relays[0].URL = "http://203.0.113.10:7443/v1/run-relays/rl_x" },
		"no cert":      func(p *Plan) { p.Relays[0].CertSHA256 = "" },
		"twice":        func(p *Plan) { p.Relays = append(p.Relays, p.Relays[0]) },
	} {
		copied := plan
		copied.Relays = []PlanRelay{plan.Relays[0]}
		copied.Relays[0].Tokens = map[string]string{"node_a": tokenA, "node_b": strings.Repeat("b", 43)}
		change(&copied)
		if err := copied.Validate(time.Now()); err == nil {
			t.Errorf("%s: a bad relay passed", name)
		}
	}
}

func TestRelaysRefreshAtTheSameVersion(t *testing.T) {
	identity, _ := testIdentity(t, "worker-a")
	table, err := OpenTable(filepath.Join(t.TempDir(), "table.json"), identity)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := NewToken()
	plan := Plan{CircuitID: "c", WorkloadID: "c", PlanVersion: 1 << 32, Token: token, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		Peers: []Peer{{WorkerID: identity.WorkerID, NodeID: identity.NodeID}, {WorkerID: "wb", NodeID: "node_b"}}}
	if err := table.Upsert(plan); err != nil {
		t.Fatal(err)
	}
	relayed := plan
	nodes := [2]string{identity.NodeID, "node_b"}
	if nodes[1] < nodes[0] {
		nodes = [2]string{nodes[1], nodes[0]}
	}
	relayed.Relays = []PlanRelay{{RelayID: "rl_x", Nodes: nodes, URL: "https://203.0.113.10:7443/v1/run-relays/rl_x", CertSHA256: strings.Repeat("d", 64),
		Tokens: map[string]string{identity.NodeID: strings.Repeat("a", 43)}}}
	if !RelaysRefresh(plan, relayed) {
		t.Fatal("other relays only is not a refresh")
	}
	if err := table.Upsert(relayed); err != nil {
		t.Fatalf("the same plan with a relay: %v", err)
	}
	if current, _ := table.Plan("c"); len(current.Relays) != 1 {
		t.Fatalf("the relay was not kept: %+v", current)
	}
	moved := relayed
	moved.Peers = []Peer{relayed.Peers[0], {WorkerID: "wb", NodeID: "node_b", Endpoint: "203.0.113.11:7443"}}
	if RelaysRefresh(relayed, moved) || table.Upsert(moved) == nil {
		t.Fatal("another peer at the same version was taken as a relay refresh")
	}
}
