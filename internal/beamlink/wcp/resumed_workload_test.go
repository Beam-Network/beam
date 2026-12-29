package wcp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/resources"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type seatHandler struct {
	died, testEnded <-chan struct{}
	cancelled       chan<- struct{}
}

func (seatHandler) Kind() domain.Kind          { return domain.KindRunSeat }
func (seatHandler) Validate(domain.Spec) error { return nil }

func (h seatHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		workloadprogress.Report(ctx, map[string]string{"status": "ready"})
		select {
		case <-ctx.Done():
			close(h.cancelled)
			return domain.Result{}, ctx.Err()
		case <-h.died:
			<-h.testEnded
			return domain.Result{}, errors.New("the Worker process is gone")
		case <-ticker.C:
		}
	}
}

type acceptingSink struct{}

func (acceptingSink) DeliverResult(context.Context, dispatch.Record, domain.Result) error { return nil }

func TestWCPCancelsAWorkloadAWorkerResumesAfterItsRecordEnded(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	workers, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1"})
	if err != nil {
		t.Fatal(err)
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: NodeID(publicKey), InstanceID: "instance-1"}
	if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: identity.WorkerID,
		NodeID: identity.NodeID, Status: "active"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer("orchestrator-1", workers, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = server.Serve(ctx, listener) }()
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1"}, workers, server, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	tasks.RegisterSink(dispatch.SourceRun, acceptingSink{})
	go func() {
		for event := range server.Progress() {
			_ = tasks.HandleProgressContext(ctx, event.WorkerID, event.Progress)
		}
	}()
	go func() {
		for event := range server.Results() {
			_ = tasks.HandleResult(ctx, event.Result)
		}
	}()

	capacity := domain.Resources{CPUMillis: 1000, MemoryBytes: 64 << 20, Connections: 10, Streams: 10}
	startWorker := func(store runtime.Store, handler seatHandler, recover bool) context.CancelFunc {
		t.Helper()
		governor, _ := resources.NewGovernor(capacity)
		handlers := runtime.NewRegistry()
		if err := handlers.Register(handler); err != nil {
			t.Fatal(err)
		}
		engine, err := runtime.NewEngine(identity.WorkerID, []string{"run.seat"}, handlers, governor, store)
		if err != nil {
			t.Fatal(err)
		}
		workerContext, stop := context.WithCancel(ctx)
		if recover {
			if err := engine.Recover(workerContext); err != nil {
				t.Fatal(err)
			}
		}
		client, err := NewClient(ClientConfig{Address: listener.Addr().String(), TLSConfig: clientTLS, PrivateKey: privateKey,
			Identity: identity, SoftwareVersion: "test", Capabilities: []string{"run.seat"}, TotalResources: capacity,
			Engine: engine, Governor: governor, Store: store,
			ReconnectMinimum: 10 * time.Millisecond, ReconnectMaximum: 50 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = client.Run(workerContext) }()
		return stop
	}

	died, testEnded := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(testEnded) })
	firstStore := runtime.NewMemoryStore()
	stopFirst := startWorker(firstStore, seatHandler{died: died, testEnded: testEnded, cancelled: make(chan struct{})}, false)
	waitFor(t, 2*time.Second, func() bool { return server.Connected(identity.WorkerID) })
	now := time.Now()
	spec := domain.Spec{WorkloadID: "x-s0-serve", AttemptID: "s0-serve-a1", Kind: domain.KindRunSeat, Class: domain.ClassService,
		Source: domain.Source{System: "run", Reference: "drun_1/s0-serve"}, RequiredCapabilities: []string{"run.seat"},
		Resources: domain.Resources{MemoryBytes: 1 << 20},
		Lease:     domain.Lease{OfferExpiresAt: now.Add(time.Minute), AssignmentExpiresAt: now.Add(time.Hour)},
		Payload:   json.RawMessage(`{}`)}
	if _, err := tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: spec.AttemptID, Spec: spec,
		WorkerID: identity.WorkerID, NodeID: identity.NodeID}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		record, ok := tasks.Record(spec.Key())
		return ok && record.State == dispatch.StateRunning
	})

	close(died)
	stopFirst()
	waitFor(t, 2*time.Second, func() bool { return !server.Connected(identity.WorkerID) })
	restartStore := runtime.NewMemoryStore()
	for _, record := range firstStore.List() {
		if err := restartStore.Create(record); err != nil {
			t.Fatal(err)
		}
	}

	if err := tasks.HandleResult(ctx, domain.Result{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, State: domain.StateCancelled,
		ErrorCode: "cancelled", ErrorMessage: "stopped without its Worker: seat stopped: lost", CompletedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	cancelled := make(chan struct{})
	stopRestarted := startWorker(restartStore, seatHandler{died: make(chan struct{}), testEnded: testEnded, cancelled: cancelled}, true)
	defer stopRestarted()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the restarted Worker kept running a seat whose record ended")
	}
	waitFor(t, 2*time.Second, func() bool {
		record, err := restartStore.Get(spec.Key())
		return err == nil && record.State == domain.StateCancelled
	})
	if record, _ := tasks.Record(spec.Key()); record.State != dispatch.StateCancelled || record.Result.ErrorMessage != "stopped without its Worker: seat stopped: lost" {
		t.Fatalf("the orchestrator's record changed: %+v", record)
	}
}
