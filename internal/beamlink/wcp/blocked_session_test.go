package wcp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestOfferToStalledWorkerDoesNotBlockOtherWorkers(t *testing.T) {
	previous := frameWriteTimeout
	frameWriteTimeout = time.Second
	t.Cleanup(func() { frameWriteTimeout = previous })
	server, _ := newBlockedSessionServer(t)
	stalled, _ := addPipeSession(t, server, "worker-stalled")
	_, healthyPeer := addPipeSession(t, server, "worker-healthy")
	answerOffers(t, server, healthyPeer)

	stalledResult := make(chan error, 1)
	go func() {
		_, err := server.Offer(context.Background(), "worker-stalled", blockedSessionSpec("work-stalled"))
		stalledResult <- err
	}()
	waitFor(t, time.Second, func() bool { return pendingOffers(server) == 1 })
	healthyResult := make(chan error, 1)
	go func() {
		if !server.Connected("worker-stalled") || !server.Connected("worker-healthy") {
			healthyResult <- errors.New("workers are not connected")
			return
		}
		decision, err := server.Offer(context.Background(), "worker-healthy", blockedSessionSpec("work-healthy"))
		if err == nil && !decision.Accepted {
			err = errors.New("healthy worker declined the offer")
		}
		healthyResult <- err
	}()
	select {
	case err := <-healthyResult:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-stalledResult:
		t.Fatalf("healthy worker waited for the stalled worker's offer, which ended with %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("healthy worker was blocked by the stalled worker")
	}
	select {
	case err := <-stalledResult:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("stalled offer err=%v, want the write deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("offer to a stalled worker did not time out")
	}
	select {
	case <-stalled.done:
	default:
		t.Fatal("failed write did not close the stalled session")
	}
	if pending := pendingOffers(server); pending != 0 {
		t.Fatalf("%d offers still pending", pending)
	}
}

func TestOfferFailsWhenWorkerNeverDecides(t *testing.T) {
	previous := offerDecisionTimeout
	offerDecisionTimeout = 200 * time.Millisecond
	t.Cleanup(func() { offerDecisionTimeout = previous })
	server, _ := newBlockedSessionServer(t)
	session, peer := addPipeSession(t, server, "worker-silent")
	offered := make(chan Envelope, 1)
	go func() {
		envelope, _ := newFramedConn(peer).read()
		offered <- envelope
	}()

	started := time.Now()
	if _, err := server.Offer(context.Background(), "worker-silent", blockedSessionSpec("work-silent")); err == nil {
		t.Fatal("offer without a decision succeeded")
	}
	if elapsed := time.Since(started); elapsed < offerDecisionTimeout || elapsed > 5*time.Second {
		t.Fatalf("offer failed after %s, want the %s decision timeout", elapsed, offerDecisionTimeout)
	}
	if envelope := <-offered; envelope.Type != TypeOffer {
		t.Fatalf("worker received %q, want an offer", envelope.Type)
	}
	if pending := pendingOffers(server); pending != 0 {
		t.Fatalf("%d offers still pending", pending)
	}
	select {
	case <-session.done:
		t.Fatal("decision timeout closed the session")
	default:
	}
}

func TestSessionTeardownReleasesBlockedOffer(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	serverTLS.SessionTicketsDisabled = true
	clientTLS.NextProtos = []string{ALPN}
	server, registry := newBlockedSessionServer(t)
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-teardown", OrchestratorID: "orchestrator-1", NodeID: NodeID(publicKey), InstanceID: "instance-1"}
	if err := registry.Join(orchestratordomain.Membership{
		OrchestratorID: "orchestrator-1", WorkerID: identity.WorkerID, NodeID: identity.NodeID, Status: "active",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	connection, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		server.handle(context.Background(), tls.Server(connection, serverTLS))
	}()
	worker := newFramedConn(tls.Client(peer, clientTLS))
	challengeEnvelope, err := worker.read()
	if err != nil {
		t.Fatal(err)
	}
	challenge, err := decodePayload[Challenge](challengeEnvelope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.write(TypeHello, challengeEnvelope.MessageID, Hello{
		Identity: identity, PublicKey: base64.RawURLEncoding.EncodeToString(publicKey),
		Signature: SignHello(privateKey, challenge, identity), SoftwareVersion: "test",
	}, challengeEnvelope.Sequence); err != nil {
		t.Fatal(err)
	}
	if welcome, err := worker.read(); err != nil || welcome.Type != TypeWelcome {
		t.Fatalf("welcome=%+v err=%v", welcome, err)
	}

	offered := make(chan error, 1)
	go func() {
		_, err := server.Offer(context.Background(), identity.WorkerID, blockedSessionSpec("work-teardown"))
		offered <- err
	}()
	waitFor(t, time.Second, func() bool { return pendingOffers(server) == 1 })
	time.Sleep(100 * time.Millisecond)
	if _, err := worker.writer.Write(make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-offered:
		if err == nil {
			t.Fatal("offer on a torn down session succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session teardown did not release the blocked offer")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("session teardown did not finish")
	}
	if server.Connected(identity.WorkerID) {
		t.Fatal("torn down session is still connected")
	}
}

func newBlockedSessionServer(t *testing.T) (*Server, *orchestratorregistry.Registry) {
	t.Helper()
	registry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1"})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer("orchestrator-1", registry, 1)
	if err != nil {
		t.Fatal(err)
	}
	return server, registry
}

func addPipeSession(t *testing.T, server *Server, workerID string) (*Session, net.Conn) {
	t.Helper()
	connection, peer := net.Pipe()
	session := &Session{
		workerID: workerID, identity: domain.Identity{WorkerID: workerID}, connection: connection,
		framed: newFramedConn(connection), server: server, done: make(chan struct{}),
	}
	server.mu.Lock()
	server.sessions[workerID] = session
	server.mu.Unlock()
	t.Cleanup(func() {
		session.close()
		_ = peer.Close()
	})
	return session, peer
}

func answerOffers(t *testing.T, server *Server, peer net.Conn) {
	t.Helper()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		framed := newFramedConn(peer)
		for {
			envelope, err := framed.read()
			if err != nil {
				return
			}
			spec, err := decodePayload[domain.Spec](envelope)
			if err != nil {
				return
			}
			payload, err := json.Marshal(runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true})
			if err != nil {
				return
			}
			_ = server.handleDecision(Envelope{ReplyTo: envelope.MessageID, Type: TypeDecision, Payload: payload})
		}
	}()
	t.Cleanup(func() {
		_ = peer.Close()
		<-answered
	})
}

func pendingOffers(server *Server) int {
	server.mu.RLock()
	defer server.mu.RUnlock()
	return len(server.pending)
}

func blockedSessionSpec(workloadID string) domain.Spec {
	return domain.Spec{WorkloadID: workloadID, AttemptID: "attempt-1", Kind: domain.KindActionExecute, Class: domain.ClassJob}
}
