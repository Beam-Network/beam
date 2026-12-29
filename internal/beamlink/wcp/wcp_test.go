package wcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/evidence"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/resources"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestWCPDispatchesWorkloadOverAuthenticatedPersistentSession(t *testing.T) {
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
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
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
	handlers := runtime.NewRegistry()
	if err := handlers.Register(echoHandler{}); err != nil {
		t.Fatal(err)
	}
	store := runtime.NewMemoryStore()
	engine, err := runtime.NewEngine(identity.WorkerID, []string{"action.execute"}, handlers, governor, store)
	if err != nil {
		t.Fatal(err)
	}
	receiptJournal := evidence.NewMemoryJournal()
	receiptRecorder, err := evidence.NewRecorder(identity, privateKey, receiptJournal, store)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = receiptRecorder.Run(ctx, engine.Results()) }()
	client, err := NewClient(ClientConfig{
		Address: listener.Addr().String(), TLSConfig: clientTLS, PrivateKey: privateKey,
		Identity: identity, SoftwareVersion: "test", Capabilities: []string{"action.execute"},
		TotalResources: capacity, Engine: engine, Governor: governor, Store: store,
		Receipts:         receiptRecorder,
		ReconnectMinimum: 10 * time.Millisecond, ReconnectMaximum: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()
	waitFor(t, 2*time.Second, func() bool { return orchestrator.Connected(identity.WorkerID) })

	now := time.Now()
	spec := domain.Spec{
		WorkloadID: "work-1", AttemptID: "attempt-1", Identity: identity,
		Kind: domain.KindActionExecute, Class: domain.ClassJob,
		RequiredCapabilities: []string{"action.execute"}, Resources: domain.Resources{MemoryBytes: 1 << 20},
		Lease: domain.Lease{OfferExpiresAt: now.Add(time.Minute)}, Payload: json.RawMessage(`{"input":"hello"}`),
	}
	offerContext, cancelOffer := context.WithTimeout(ctx, 2*time.Second)
	defer cancelOffer()
	decision, err := orchestrator.Offer(offerContext, identity.WorkerID, spec)
	if err != nil || !decision.Accepted {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	if err := orchestrator.Commit(ctx, identity.WorkerID, domain.Commit{
		WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, PlanVersion: 1,
		AssignmentToken: "signed", AssignmentExpiresAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-orchestrator.Progress():
		if event.WorkerID != identity.WorkerID || event.Progress.Outputs["phase"] != "activated" {
			t.Fatalf("unexpected progress: %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WCP progress")
	}
	select {
	case event := <-orchestrator.Checkpoints():
		if event.WorkerID != identity.WorkerID || event.Checkpoint.Schema != "beam.test.echo/1" || event.Checkpoint.Sequence != 1 {
			t.Fatalf("unexpected checkpoint: %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WCP checkpoint")
	}
	select {
	case event := <-orchestrator.Results():
		if event.WorkerID != identity.WorkerID || event.Result.State != domain.StateCompleted || event.Result.Outputs["echo"] != "ok" {
			t.Fatalf("unexpected result: %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WCP result")
	}
	select {
	case event := <-orchestrator.Receipts():
		if event.WorkerID != identity.WorkerID || event.Receipt.Type != evidence.ReceiptWorkload || event.Receipt.Event != string(domain.StateCompleted) {
			t.Fatalf("unexpected receipt: %+v", event)
		}
		if err := event.Receipt.Verify(); err != nil {
			t.Fatalf("Orchestrator received invalid receipt: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for signed WCP receipt")
	}
	waitFor(t, 2*time.Second, func() bool {
		record, getErr := store.Get(spec.Key())
		return getErr == nil && record.State == domain.StateReceiptCommitted && len(receiptRecorder.Pending()) == 0
	})
	if events := orchestrator.Journal().Events(); len(events) != 0 {
		t.Fatalf("workload traffic was written to the WCP journal: %+v", events)
	}
}

func TestWCPReplaysPendingReceiptFromPreviousWorkerInstance(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	orchestratorRegistry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-replay", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	publicKey, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	currentIdentity := domain.Identity{WorkerID: "worker-replay", OrchestratorID: "orchestrator-replay", NodeID: NodeID(publicKey), InstanceID: "instance-2"}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{
		OrchestratorID: currentIdentity.OrchestratorID, WorkerID: currentIdentity.WorkerID, NodeID: currentIdentity.NodeID, Status: "active",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	orchestrator, err := NewServer(currentIdentity.OrchestratorID, orchestratorRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = orchestrator.Serve(ctx, listener) }()

	previousIdentity := currentIdentity
	previousIdentity.InstanceID = "instance-1"
	now := time.Now().UTC()
	receipt, err := evidence.NewWorkloadReceipt(previousIdentity, privateKey, domain.Spec{
		WorkloadID: "work-before-restart", AttemptID: "attempt-1", Identity: previousIdentity, Kind: domain.KindActionExecute,
	}, domain.Result{WorkloadID: "work-before-restart", AttemptID: "attempt-1", State: domain.StateCompleted,
		StartedAt: now.Add(-time.Second), CompletedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	receiptJournal := evidence.NewMemoryJournal()
	if inserted, err := receiptJournal.Put(receipt); err != nil || !inserted {
		t.Fatalf("inserted=%v err=%v", inserted, err)
	}
	store := runtime.NewMemoryStore()
	recorder, err := evidence.NewRecorder(currentIdentity, privateKey, receiptJournal, store)
	if err != nil {
		t.Fatal(err)
	}
	capacity := domain.Resources{CPUMillis: 100, MemoryBytes: 1 << 20}
	governor, _ := resources.NewGovernor(capacity)
	engine, _ := runtime.NewEngine(currentIdentity.WorkerID, nil, runtime.NewRegistry(), governor, store)
	client, err := NewClient(ClientConfig{
		Address: listener.Addr().String(), TLSConfig: clientTLS, PrivateKey: privateKey,
		Identity: currentIdentity, SoftwareVersion: "test", TotalResources: capacity,
		Engine: engine, Governor: governor, Store: store, Receipts: recorder,
		ReconnectMinimum: 10 * time.Millisecond, ReconnectMaximum: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = client.Run(ctx) }()
	select {
	case event := <-orchestrator.Receipts():
		if event.Receipt.ReceiptID != receipt.ReceiptID || event.Receipt.InstanceID != previousIdentity.InstanceID {
			t.Fatalf("unexpected replayed receipt: %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for receipt replay after restart")
	}
	waitFor(t, 2*time.Second, func() bool { return len(recorder.Pending()) == 0 })
}

func TestWCPBoundsReceiptReplaySoOffersAreNotStarved(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{
		WorkerID: "worker-replay-batch", OrchestratorID: "orchestrator-replay-batch",
		NodeID: NodeID(publicKey), InstanceID: "instance-1",
	}
	journal := evidence.NewMemoryJournal()
	now := time.Now().UTC()
	for index := 0; index < maxOutstandingReceiptReplays+3; index++ {
		workloadID := fmt.Sprintf("work-%d", index)
		receipt, receiptErr := evidence.NewWorkloadReceipt(identity, privateKey, domain.Spec{
			WorkloadID: workloadID, AttemptID: "attempt-1", Identity: identity, Kind: domain.KindActionExecute,
		}, domain.Result{
			WorkloadID: workloadID, AttemptID: "attempt-1", State: domain.StateCompleted,
			StartedAt: now.Add(-time.Second), CompletedAt: now,
		})
		if receiptErr != nil {
			t.Fatal(receiptErr)
		}
		if inserted, putErr := journal.Put(receipt); putErr != nil || !inserted {
			t.Fatalf("inserted=%v err=%v", inserted, putErr)
		}
	}
	recorder, err := evidence.NewRecorder(identity, privateKey, journal, runtime.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{config: ClientConfig{Receipts: recorder}}
	var wire bytes.Buffer
	sent := make(map[string]time.Time)
	if err := client.replayReceipts(newFramedConn(&wire), sent); err != nil {
		t.Fatal(err)
	}
	if len(sent) != maxOutstandingReceiptReplays {
		t.Fatalf("replayed %d receipts, want bounded window of %d", len(sent), maxOutstandingReceiptReplays)
	}
	if wire.Len() == 0 {
		t.Fatal("receipt replay did not write any WCP frames")
	}
	firstWireBytes := wire.Len()
	for receiptID := range sent {
		sent[receiptID] = now.Add(-time.Hour)
	}
	if err := client.replayReceipts(newFramedConn(&wire), sent); err != nil {
		t.Fatal(err)
	}
	if wire.Len() != firstWireBytes {
		t.Fatal("receipt replay retransmitted unacknowledged receipts on a live session")
	}
	acknowledged := 0
	for receiptID := range sent {
		if acknowledged == 2 {
			break
		}
		if err := recorder.Acknowledge(receiptID, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		acknowledged++
	}
	if err := client.replayReceipts(newFramedConn(&wire), sent); err != nil {
		t.Fatal(err)
	}
	if len(sent) != maxOutstandingReceiptReplays+acknowledged {
		t.Fatalf("sent %d receipts after %d ACKs, want %d", len(sent), acknowledged,
			maxOutstandingReceiptReplays+acknowledged)
	}
}

func TestWCPReplaysNewestActiveProgressFirstInBoundedBatches(t *testing.T) {
	store := runtime.NewMemoryStore()
	now := time.Now().UTC()
	for index := 0; index < maxWorkloadReplayBatch+3; index++ {
		workloadID := fmt.Sprintf("active-%02d", index)
		observedAt := now.Add(time.Duration(index) * time.Second)
		record := runtime.Record{
			Spec: domain.Spec{WorkloadID: workloadID, AttemptID: "attempt-1"}, State: domain.StateRunning,
			Progress: &domain.Progress{WorkloadID: workloadID, AttemptID: "attempt-1", State: domain.StateRunning,
				ObservedAt: observedAt},
			CreatedAt: observedAt, UpdatedAt: observedAt,
		}
		if err := store.Create(record); err != nil {
			t.Fatal(err)
		}
	}
	terminalAt := now.Add(time.Hour)
	terminal := runtime.Record{
		Spec: domain.Spec{WorkloadID: "terminal-newest", AttemptID: "attempt-1"}, State: domain.StateReceiptCommitted,
		Progress: &domain.Progress{WorkloadID: "terminal-newest", AttemptID: "attempt-1", State: domain.StateRunning,
			ObservedAt: terminalAt},
		Result: &domain.Result{WorkloadID: "terminal-newest", AttemptID: "attempt-1", State: domain.StateCompleted,
			StartedAt: terminalAt.Add(-time.Second), CompletedAt: terminalAt},
		CreatedAt: terminalAt, UpdatedAt: terminalAt,
	}
	if err := store.Create(terminal); err != nil {
		t.Fatal(err)
	}
	for _, state := range []domain.State{domain.StateCompleted, domain.StateFailed, domain.StateCancelled, domain.StateExpired} {
		record := terminal
		record.Spec.WorkloadID = "terminal-" + string(state)
		record.Spec.Lease.AssignmentExpiresAt = now.Add(-time.Second)
		record.State = state
		if err := store.Create(record); err != nil {
			t.Fatal(err)
		}
	}
	client := &Client{config: ClientConfig{Store: store}}
	var wire bytes.Buffer
	sent := make(map[string]struct{})
	if err := client.replayProgress(newFramedConn(&wire), client.workloadSnapshot(), sent); err != nil {
		t.Fatal(err)
	}
	if len(sent) != maxWorkloadReplayBatch {
		t.Fatalf("replayed %d progress events, want bounded batch of %d", len(sent), maxWorkloadReplayBatch)
	}
	envelope, err := newFramedConn(&wire).read()
	if err != nil {
		t.Fatal(err)
	}
	progress, err := decodePayload[domain.Progress](envelope)
	if err != nil {
		t.Fatal(err)
	}
	wantNewest := fmt.Sprintf("active-%02d", maxWorkloadReplayBatch+2)
	if progress.WorkloadID != wantNewest {
		t.Fatalf("first replayed workload = %q, want newest active workload %q", progress.WorkloadID, wantNewest)
	}
	if _, exists := sent[terminal.Spec.Key()+"/"+terminal.Progress.ObservedAt.UTC().Format(time.RFC3339Nano)]; exists {
		t.Fatal("terminal workload progress was replayed")
	}
}

func TestWCPDistributesAndReplaysCircuitRevocation(t *testing.T) {
	serverTLS, clientTLS := testTLSConfigs(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	orchestratorRegistry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-circuits", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	orchestrator, err := NewServer("orchestrator-circuits", orchestratorRegistry, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = orchestrator.Serve(ctx, listener) }()

	type workerFixture struct {
		identity   domain.Identity
		privateKey ed25519.PrivateKey
		endpoint   string
		circuits   *recordingCircuitController
		engine     *runtime.Engine
		governor   *resources.Governor
		store      runtime.Store
		receipts   *evidence.Recorder
	}
	fixtures := make([]workerFixture, 2)
	for index := range fixtures {
		publicKey, privateKey, keyErr := ed25519.GenerateKey(rand.Reader)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		identity := domain.Identity{
			WorkerID: fmt.Sprintf("worker-%d", index+1), OrchestratorID: "orchestrator-circuits",
			NodeID: NodeID(publicKey), InstanceID: fmt.Sprintf("instance-%d", index+1),
		}
		if err := orchestratorRegistry.Join(orchestratordomain.Membership{
			OrchestratorID: identity.OrchestratorID, WorkerID: identity.WorkerID, NodeID: identity.NodeID, Status: "active",
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
		capacity := domain.Resources{CPUMillis: 100, MemoryBytes: 1 << 20, Connections: 2, Streams: 2}
		governor, _ := resources.NewGovernor(capacity)
		store := runtime.NewMemoryStore()
		engine, engineErr := runtime.NewEngine(identity.WorkerID, nil, runtime.NewRegistry(), governor, store)
		if engineErr != nil {
			t.Fatal(engineErr)
		}
		receiptRecorder, recorderErr := evidence.NewRecorder(identity, privateKey, evidence.NewMemoryJournal(), store)
		if recorderErr != nil {
			t.Fatal(recorderErr)
		}
		fixtures[index] = workerFixture{
			identity: identity, privateKey: privateKey, endpoint: fmt.Sprintf("127.0.0.1:%d", 9001+index),
			circuits: &recordingCircuitController{}, engine: engine, governor: governor, store: store, receipts: receiptRecorder,
		}
	}
	start := func(runContext context.Context, fixture workerFixture) {
		client, clientErr := NewClient(ClientConfig{
			Address: listener.Addr().String(), TLSConfig: clientTLS, PrivateKey: fixture.privateKey,
			Identity: fixture.identity, SoftwareVersion: "test", TotalResources: fixture.governor.Snapshot().Capacity,
			Engine: fixture.engine, Governor: fixture.governor, Store: fixture.store,
			CircuitEndpoint: fixture.endpoint, Circuits: fixture.circuits, Receipts: fixture.receipts,
			ReconnectMinimum: 10 * time.Millisecond, ReconnectMaximum: 50 * time.Millisecond,
		})
		if clientErr != nil {
			t.Fatal(clientErr)
		}
		go func() { _ = client.Run(runContext) }()
	}
	firstContext, stopFirst := context.WithCancel(ctx)
	secondContext, stopSecond := context.WithCancel(ctx)
	defer stopFirst()
	defer stopSecond()
	start(firstContext, fixtures[0])
	start(secondContext, fixtures[1])
	for _, fixture := range fixtures {
		fixture := fixture
		waitFor(t, 2*time.Second, func() bool {
			observation, ok := orchestratorRegistry.Observation(fixture.identity.WorkerID)
			return ok && observation.CircuitEndpoint == fixture.endpoint
		})
	}
	plan := circuit.Plan{
		CircuitID: "circuit-wcp", WorkloadID: "workload-wcp", PlanVersion: 1,
		ExpiresAt: time.Now().Add(time.Minute), Peers: []circuit.Peer{
			{WorkerID: fixtures[0].identity.WorkerID, NodeID: fixtures[0].identity.NodeID, Endpoint: fixtures[0].endpoint},
			{WorkerID: fixtures[1].identity.WorkerID, NodeID: fixtures[1].identity.NodeID, Endpoint: fixtures[1].endpoint},
		},
	}
	if err := orchestrator.UpsertCircuit(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures {
		fixture := fixture
		waitFor(t, 2*time.Second, func() bool { return fixture.circuits.planCount() == 1 })
	}
	authorizedReceipts := make(map[string]struct{})
	for len(authorizedReceipts) < len(fixtures) {
		select {
		case event := <-orchestrator.Receipts():
			if event.Receipt.Type != evidence.ReceiptCircuit || event.Receipt.Event != "authorized" || event.Receipt.CircuitID != plan.CircuitID {
				t.Fatalf("unexpected circuit receipt: %+v", event)
			}
			authorizedReceipts[event.WorkerID] = struct{}{}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for circuit authorization receipts")
		}
	}
	if err := orchestrator.UpsertCircuit(ctx, plan); err != nil {
		t.Fatalf("idempotent plan retry: %v", err)
	}
	for _, fixture := range fixtures {
		fixture := fixture
		waitFor(t, 2*time.Second, func() bool { return fixture.circuits.planCount() == 2 })
	}

	stopSecond()
	waitFor(t, 2*time.Second, func() bool { return !orchestrator.Connected(fixtures[1].identity.WorkerID) })
	revocation := circuit.Revocation{CircuitID: plan.CircuitID, PlanVersion: 2, Reason: "completed"}
	if err := orchestrator.RevokeCircuit(ctx, revocation); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return fixtures[0].circuits.revocationCount() == 1 })
	select {
	case event := <-orchestrator.Receipts():
		if event.WorkerID != fixtures[0].identity.WorkerID || event.Receipt.Type != evidence.ReceiptCircuit || event.Receipt.Event != "revoked" {
			t.Fatalf("unexpected online revocation receipt: %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for online revocation receipt")
	}
	if fixtures[1].circuits.revocationCount() != 0 {
		t.Fatal("offline Worker unexpectedly received revocation")
	}

	reconnectedContext, stopReconnected := context.WithCancel(ctx)
	defer stopReconnected()
	start(reconnectedContext, fixtures[1])
	waitFor(t, 2*time.Second, func() bool { return fixtures[1].circuits.revocationCount() == 1 })
	select {
	case event := <-orchestrator.Receipts():
		if event.WorkerID != fixtures[1].identity.WorkerID || event.Receipt.Type != evidence.ReceiptCircuit || event.Receipt.Event != "revoked" {
			t.Fatalf("unexpected replayed revocation receipt: %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replayed revocation receipt")
	}
}

type recordingCircuitController struct {
	mu          sync.Mutex
	plans       []circuit.Plan
	revocations []circuit.Revocation
}

func (c *recordingCircuitController) Upsert(plan circuit.Plan) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plans = append(c.plans, plan)
	return nil
}

func (c *recordingCircuitController) Revoke(revocation circuit.Revocation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revocations = append(c.revocations, revocation)
	return nil
}

func (c *recordingCircuitController) planCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.plans)
}

func (c *recordingCircuitController) revocationCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.revocations)
}

type echoHandler struct{}

func (echoHandler) Kind() domain.Kind          { return domain.KindActionExecute }
func (echoHandler) Validate(domain.Spec) error { return nil }

func (echoHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	workloadprogress.Report(ctx, map[string]string{"phase": "activated"})
	if err := workloadcheckpoint.Save(ctx, "beam.test.echo/1", map[string]string{"phase": "activated"}, map[string]bool{"activated": true}); err != nil {
		return domain.Result{}, err
	}
	return domain.Result{Outputs: map[string]string{"echo": "ok"}}, nil
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition was not met")
}

func testTLSConfigs(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, NextProtos: []string{ALPN}},
		&tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: "localhost"}
}
