package circuit

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestDialRule(t *testing.T) {
	public := func(node string) Peer { return Peer{WorkerID: "w" + node, NodeID: node, Endpoint: "203.0.113.10:7443"} }
	home := func(node string) Peer { return Peer{WorkerID: "w" + node, NodeID: node} }
	for _, test := range []struct {
		name       string
		self, peer Peer
		want       LinkRule
	}{
		{"two public Workers: the lower node id dials", public("node_a"), public("node_b"), LinkDial},
		{"two public Workers: the higher node id waits", public("node_b"), public("node_a"), LinkWait},
		{"a home Worker dials a public one, whatever the ids", home("node_z"), public("node_a"), LinkDial},
		{"a public Worker waits for a home one", public("node_a"), home("node_z"), LinkWait},
		{"two home Workers need a relay", home("node_a"), home("node_b"), LinkNeedsRelay},
	} {
		if got := DialRule(test.self, test.peer); got != test.want {
			t.Errorf("%s: %v, want %v", test.name, got, test.want)
		}
	}
	plan := Plan{CircuitID: "c", WorkloadID: "c", PlanVersion: 1, Token: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ExpiresAt: time.Now().Add(time.Minute),
		Peers: []Peer{public("node_a"), home("node_b")}}
	if err := plan.Validate(time.Now()); err != nil {
		t.Fatalf("a plan with a dial_only peer: %v", err)
	}
	plan.Peers[1].StandbyEndpoints = []string{"203.0.113.11:7443"}
	if err := plan.Validate(time.Now()); err == nil {
		t.Fatal("a dial_only peer with standby endpoints passed")
	}
}

func TestDialOnlyWorkerOpensTheLinkBothWaysRide(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-public")
	identityB, keyB := testIdentity(t, "worker-home")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	tableB, _ := OpenTable(filepath.Join(t.TempDir(), "b.json"), identityB)
	serviceA, _ := NewService(identityA, keyA, tableA)
	serviceB, _ := NewService(identityB, keyB, tableB)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpointA, err := serviceA.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serviceB.Start(ctx)
	token, _ := NewToken()
	plan := Plan{CircuitID: "circuit-reverse", WorkloadID: "workload-reverse", PlanVersion: 1,
		Token: token, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID},
		}}
	for _, service := range []*Service{serviceA, serviceB} {
		if err := service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}

	file := make([]byte, 1<<20)
	_, _ = rand.Read(file)
	send := func(from, to *Service, toNode, protocol string) {
		t.Helper()
		accepted := make(chan *Conn, 1)
		go func() {
			connection, _ := to.AcceptFor(ctx, protocol, plan.WorkloadID)
			accepted <- connection
		}()
		dialContext, dialCancel := context.WithTimeout(ctx, 15*time.Second)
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
			t.Fatalf("%s: received %d bytes (%v), want the file", protocol, len(received), err)
		}
		_ = incoming.Close()
	}
	send(serviceA, serviceB, identityB.NodeID, "beam.test/to-home")
	send(serviceB, serviceA, identityA.NodeID, "beam.test/to-public")

	for _, service := range []*Service{serviceA, serviceB} {
		service.sessionMu.Lock()
		count := len(service.sessions)
		var initiator string
		for _, session := range service.sessions {
			initiator = session.initiator
		}
		service.sessionMu.Unlock()
		if count != 1 || initiator != identityB.NodeID {
			t.Fatalf("sessions %d, initiator %s; want one, opened by the home Worker %s", count, initiator, identityB.NodeID)
		}
	}

	plan.PlanVersion = 2
	for _, service := range []*Service{serviceA, serviceB} {
		if err := service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}
	send(serviceA, serviceB, identityB.NodeID, "beam.test/after-bump")
}

func TestStreamToASilentDialOnlyPeerFails(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-public")
	identityB, _ := testIdentity(t, "worker-home")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	serviceA, _ := NewService(identityA, keyA, tableA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpointA, _ := serviceA.Listen(ctx, "127.0.0.1:0")
	token, _ := NewToken()
	if err := serviceA.Upsert(Plan{CircuitID: "circuit-silent", WorkloadID: "circuit-silent", PlanVersion: 1, Token: token,
		IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID},
		}}); err != nil {
		t.Fatal(err)
	}
	dialContext, dialCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer dialCancel()
	_, err := serviceA.Dial(dialContext, "circuit-silent", identityB.NodeID, OpenRequest{Protocol: "beam.test/silent"})
	if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrPeerDialsIn)) {
		t.Fatalf("a stream to a silent dial_only peer: %v", err)
	}
}

func TestStalledPeerDoesNotHoldOtherSessions(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-public")
	identityB, keyB := testIdentity(t, "worker-home")
	identityC, _ := testIdentity(t, "worker-stalled")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	tableB, _ := OpenTable(filepath.Join(t.TempDir(), "b.json"), identityB)
	serviceA, _ := NewService(identityA, keyA, tableA)
	serviceB, _ := NewService(identityB, keyB, tableB)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpointA, _ := serviceA.Listen(ctx, "127.0.0.1:0")
	stalled, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	go func() {
		for {
			connection, err := stalled.Accept()
			if err != nil {
				return
			}
			defer connection.Close()
		}
	}()
	serviceB.Start(ctx)
	token, _ := NewToken()
	plan := Plan{CircuitID: "circuit-stalled", WorkloadID: "circuit-stalled", PlanVersion: 1, Token: token,
		IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID, Endpoint: endpointA},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID},
			{WorkerID: identityC.WorkerID, NodeID: identityC.NodeID, Endpoint: stalled.Addr().String()},
		}}
	for _, service := range []*Service{serviceA, serviceB} {
		if err := service.Upsert(plan); err != nil {
			t.Fatal(err)
		}
	}

	time.Sleep(1500 * time.Millisecond)
	accepted := make(chan *Conn, 1)
	go func() {
		connection, _ := serviceA.AcceptFor(ctx, "beam.test/healthy", plan.WorkloadID)
		accepted <- connection
	}()
	started := time.Now()
	outgoing, err := serviceB.Dial(ctx, plan.CircuitID, identityA.NodeID, OpenRequest{Protocol: "beam.test/healthy"})
	if err != nil {
		t.Fatal(err)
	}
	defer outgoing.Close()
	if incoming := <-accepted; incoming == nil {
		t.Fatal("no stream reached the healthy peer")
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("a stream to a healthy peer took %s while another peer stalled", took)
	}
}

func TestStreamBetweenTwoDialOnlyWorkersFailsAtOnce(t *testing.T) {
	identityA, keyA := testIdentity(t, "worker-home-a")
	identityB, _ := testIdentity(t, "worker-home-b")
	tableA, _ := OpenTable(filepath.Join(t.TempDir(), "a.json"), identityA)
	serviceA, _ := NewService(identityA, keyA, tableA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serviceA.Start(ctx)
	token, _ := NewToken()
	if err := serviceA.Upsert(Plan{CircuitID: "circuit-homes", WorkloadID: "circuit-homes", PlanVersion: 1, Token: token,
		IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute), Peers: []Peer{
			{WorkerID: identityA.WorkerID, NodeID: identityA.NodeID},
			{WorkerID: identityB.WorkerID, NodeID: identityB.NodeID},
		}}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := serviceA.Dial(ctx, "circuit-homes", identityB.NodeID, OpenRequest{Protocol: "beam.test/homes"}); err == nil {
		t.Fatal("a stream between two dial_only Workers opened")
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("it failed after %s", took)
	}
	if rule, known := serviceA.LinkRule("circuit-homes", identityB.NodeID); !known || rule != LinkNeedsRelay {
		t.Fatalf("link rule: %v, %t", rule, known)
	}
}
