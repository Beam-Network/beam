package wcp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestAuthoritativeQueueSaturationClosesOnlyAffectedSession(t *testing.T) {
	for _, kind := range []string{TypeCheckpoint, TypeResult} {
		t.Run(kind, func(t *testing.T) {
			server, _ := newBlockedSessionServer(t)
			session, _ := addPipeSession(t, server, "worker-overflow")
			healthy, _ := addPipeSession(t, server, "worker-healthy")
			fillAuthoritativeQueue(server, kind)
			if err := server.handleEnvelope(session, authoritativeEnvelope(t, kind)); err == nil {
				t.Fatal("saturated queue accepted the message")
			}
			select {
			case <-session.done:
			default:
				t.Fatal("rejected authoritative message left the session alive and suppressed replay")
			}
			select {
			case <-healthy.done:
				t.Fatal("overflow closed another worker's session")
			default:
			}
			drainAuthoritativeQueue(t, server, kind)
		})
	}
}

func TestInvalidCheckpointAndAdvisoryOverflowKeepSession(t *testing.T) {
	server, _ := newBlockedSessionServer(t)
	session, _ := addPipeSession(t, server, "worker-1")
	for _, envelope := range []Envelope{
		{Type: TypeCheckpoint, Payload: json.RawMessage(`{}`)},
		{Type: TypeCheckpoint, Payload: json.RawMessage(`invalid`)},
		{Type: TypeProgress, Payload: json.RawMessage(`{}`)},
	} {
		for len(server.progress) < cap(server.progress) {
			server.progress <- ProgressEvent{}
		}
		if err := server.handleEnvelope(session, envelope); err == nil {
			t.Fatal("invalid checkpoint or saturated progress queue succeeded")
		}
		select {
		case <-session.done:
			t.Fatal("invalid checkpoint or advisory progress closed the session")
		default:
		}
	}
}

func TestWCPReplaysRejectedAuthoritativeMessageAfterAuthenticatedReconnect(t *testing.T) {
	for _, kind := range []string{TypeCheckpoint, TypeResult} {
		t.Run(kind, func(t *testing.T) {
			serverTLS, clientTLS := testTLSConfigs(t)
			listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			server, registry := newBlockedSessionServer(t)
			publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			identity := domain.Identity{WorkerID: "worker-replay", OrchestratorID: "orchestrator-1", NodeID: NodeID(publicKey), InstanceID: "instance-1"}
			if err := registry.Join(orchestratordomain.Membership{OrchestratorID: identity.OrchestratorID,
				WorkerID: identity.WorkerID, NodeID: identity.NodeID, Status: "active"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { _ = server.Serve(ctx, listener) }()
			capacity := domain.Resources{CPUMillis: 1000, MemoryBytes: 64 << 20, Connections: 10, Streams: 10}
			governor, _ := resources.NewGovernor(capacity)
			store := runtime.NewMemoryStore()
			engine, err := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
			if err != nil {
				t.Fatal(err)
			}
			envelope := authoritativeEnvelope(t, kind)
			record := runtime.Record{Spec: domain.Spec{WorkloadID: "workload-replay", AttemptID: "attempt-1"},
				State: domain.StateRunning, CreatedAt: time.Now(), UpdatedAt: time.Now()}
			if kind == TypeCheckpoint {
				checkpoint, _ := decodePayload[domain.Checkpoint](envelope)
				record.Checkpoint = &checkpoint
			} else {
				result, _ := decodePayload[domain.Result](envelope)
				record.Result, record.State = &result, domain.StateCompleted
			}
			if err := store.Create(record); err != nil {
				t.Fatal(err)
			}
			client, err := NewClient(ClientConfig{Address: listener.Addr().String(), TLSConfig: clientTLS,
				PrivateKey: privateKey, Identity: identity, SoftwareVersion: "test", TotalResources: capacity,
				Engine: engine, Governor: governor, Store: store})
			if err != nil {
				t.Fatal(err)
			}
			fillAuthoritativeQueue(server, kind)
			firstContext, firstCancel := context.WithTimeout(ctx, 3*time.Second)
			established := false
			err = client.runSession(firstContext, &established)
			timedOut := firstContext.Err() != nil
			firstCancel()
			if timedOut || !established || err == nil {
				t.Fatalf("saturated authenticated session did not fail for replay: established=%v timeout=%v err=%v", established, timedOut, err)
			}
			drainAuthoritativeQueue(t, server, kind)
			secondContext, secondCancel := context.WithCancel(ctx)
			finished := make(chan error, 1)
			go func() {
				connected := false
				finished <- client.runSession(secondContext, &connected)
			}()
			t.Cleanup(func() { secondCancel(); <-finished })
			if kind == TypeCheckpoint {
				select {
				case event := <-server.Checkpoints():
					if event.WorkerID != identity.WorkerID || !reflect.DeepEqual(event.Checkpoint, *record.Checkpoint) {
						t.Fatal("reconnect changed the stored checkpoint or worker binding")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("checkpoint did not replay after reconnect")
				}
			} else {
				select {
				case event := <-server.Results():
					if event.WorkerID != identity.WorkerID || !reflect.DeepEqual(event.Result, *record.Result) {
						t.Fatal("reconnect changed the stored result or worker binding")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("result did not replay after reconnect")
				}
			}
		})
	}
}

func authoritativeEnvelope(t *testing.T, kind string) Envelope {
	t.Helper()
	var value any = domain.Checkpoint{WorkloadID: "workload-replay", AttemptID: "attempt-1",
		Kind: domain.KindActionExecute, Schema: "beam.test/1", Sequence: 2, Payload: json.RawMessage(`{"completed":2}`)}
	if kind == TypeResult {
		value = domain.Result{WorkloadID: "workload-replay", AttemptID: "attempt-1", State: domain.StateCompleted,
			StartedAt: time.Unix(100, 0).UTC(), CompletedAt: time.Unix(101, 0).UTC(), Outputs: map[string]string{"result": "complete"}}
	}
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return Envelope{Type: kind, Payload: payload}
}

func fillAuthoritativeQueue(server *Server, kind string) {
	if kind == TypeCheckpoint {
		for len(server.checkpoints) < cap(server.checkpoints) {
			server.checkpoints <- CheckpointEvent{WorkerID: "already-queued"}
		}
	} else {
		for len(server.results) < cap(server.results) {
			server.results <- ResultEvent{WorkerID: "already-queued"}
		}
	}
}

func drainAuthoritativeQueue(t *testing.T, server *Server, kind string) {
	t.Helper()
	if kind == TypeCheckpoint {
		for range cap(server.checkpoints) {
			if event := <-server.checkpoints; event.WorkerID != "already-queued" {
				t.Fatal("overflow replaced an already queued checkpoint")
			}
		}
	} else {
		for range cap(server.results) {
			if event := <-server.results; event.WorkerID != "already-queued" {
				t.Fatal("overflow replaced an already queued result")
			}
		}
	}
}
