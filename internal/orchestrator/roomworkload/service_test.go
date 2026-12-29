package roomworkload

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type countingRoomStore struct {
	*MemoryStore[string, string, string, string, string, string]
	writes int
}

func (s *countingRoomStore) Put(record Record[string, string, string, string, string, string]) error {
	s.writes++
	return s.MemoryStore.Put(record)
}

type failedRoomSink struct{}

func (failedRoomSink) DeliverRoomWorkloadResult(context.Context, string) error {
	return errors.New("upstream unavailable")
}

type terminalStringStrategy struct{ stringStrategy }

func (terminalStringStrategy) Aggregate(RoomWorkloadDefinition[string], map[string]RoomAttempt[string, string, string, string, string]) (string, bool) {
	return "result", true
}

func TestReplayDoesNotRewriteUnchangedActiveOrFailedDeliveryState(t *testing.T) {
	now := time.Now().UTC()
	store := &countingRoomStore{MemoryStore: NewMemoryStore[string, string, string, string, string, string]()}
	record := Record[string, string, string, string, string, string]{
		Definition: RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1", Workload: "definition"},
		Attempts:   map[string]RoomAttempt[string, string, string, string, string]{"unit-1": {State: AttemptDispatched}}, Lifecycle: "running"}
	if err := store.Put(record); err != nil {
		t.Fatal(err)
	}
	service := &RoomWorkloadService[string, string, string, string, string, string, string]{
		config: Config{Now: func() time.Time { return now }}, store: store, strategy: parallelStrategy{}}
	for range 3 {
		service.Replay(context.Background())
	}
	if store.writes != 1 {
		t.Fatalf("active replay wrote %d times", store.writes)
	}
	service.strategy = terminalStringStrategy{}
	service.sink = failedRoomSink{}
	for range 3 {
		service.Replay(context.Background())
	}
	if store.writes != 2 {
		t.Fatalf("unchanged delivery error wrote %d times", store.writes)
	}
	current, _ := store.Get(record.Definition.ID)
	if current.UpstreamDelivered || current.UpstreamError != "upstream unavailable" {
		t.Fatal("retryable result was lost")
	}
}

func TestSubmitRedeemsTargetPathsConcurrently(t *testing.T) {
	now := time.Now().UTC()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
		Status: "active", Capabilities: []string{"room.media"}, Total: domain.Resources{Connections: 1, Streams: 1},
		Available: domain.Resources{Connections: 1, Streams: 1}, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, immediateControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore[string, string, string, string, string, string]()
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, parallelStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	provisioner := &parallelProvisioner{allStarted: make(chan struct{}), release: make(chan struct{})}
	service.RegisterProvisioner(provisioner)
	done := make(chan error, 1)
	go func() {
		done <- service.Submit(context.Background(), RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1",
			OfferExpiresAt: now.Add(time.Minute), Workload: "definition"})
	}()
	select {
	case <-provisioner.allStarted:
		close(provisioner.release)
	case <-time.After(time.Second):
		close(provisioner.release)
		t.Fatal("target path redemptions did not run concurrently")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	record, ok := store.Get("definition-1")
	if !ok || record.Lifecycle != "running" {
		t.Fatalf("record=%+v ok=%v", record, ok)
	}
	for pathID, target := range record.Attempts["unit-1"].Targets {
		if target.Credential == nil || *target.Credential != "credential-"+pathID {
			t.Fatalf("target %s credential=%v", pathID, target.Credential)
		}
	}
}

func TestSubmitPersistsWorkerKeyBeforeCommit(t *testing.T) {
	now := time.Now().UTC()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
		Status: "active", Capabilities: []string{"room.media"}, Total: domain.Resources{Connections: 1, Streams: 1},
		Available: domain.Resources{Connections: 1, Streams: 1}, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	control := &blockingCommitControl{started: make(chan struct{}), release: make(chan struct{})}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, control, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore[string, string, string, string, string, string]()
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, parallelStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	provisioner := &blockingSourceProvisioner{started: make(chan string, 1), release: make(chan struct{})}
	close(provisioner.release)
	service.RegisterProvisioner(provisioner)
	done := make(chan error, 1)
	go func() {
		done <- service.Submit(context.Background(), RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1",
			OfferExpiresAt: now.Add(time.Minute), Workload: "definition"})
	}()
	select {
	case <-control.started:
	case <-time.After(2 * time.Second):
		close(control.release)
		t.Fatal("worker commit was not reached")
	}
	const key = "worker-workload/attempt-1"
	record, unitID, found := service.findByWorkload(key)
	close(control.release)
	if !found || unitID != "unit-1" || record.Attempts[unitID].State != AttemptProvisioned {
		t.Fatalf("worker key was not durable before commit: found=%v unit=%s", found, unitID)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dispatch did not finish after commit")
	}
	if err := dispatcher.HandleProgressContext(context.Background(), "worker-1", domain.Progress{WorkloadID: "worker-workload",
		AttemptID: "attempt-1", State: domain.StateRunning, ObservedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := service.DeliverProgress(context.Background(), dispatch.Record{WorkloadKey: "worker-workload/stale-attempt"},
		domain.Progress{WorkloadID: "worker-workload", AttemptID: "stale-attempt", State: domain.StateRunning, ObservedAt: now}); err == nil {
		t.Fatal("stale worker progress matched a durable attempt")
	}
}

func TestIndependentDefinitionsProvisionConcurrently(t *testing.T) {
	now := time.Now().UTC()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
		Status: "active", Capabilities: []string{"room.media"}, Total: domain.Resources{Connections: 2, Streams: 2},
		Available: domain.Resources{Connections: 2, Streams: 2}, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, immediateControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore[string, string, string, string, string, string]()
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, independentStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	provisioner := &blockingSourceProvisioner{started: make(chan string, 2), release: make(chan struct{})}
	service.RegisterProvisioner(provisioner)
	done := make(chan error, 2)
	for _, id := range []string{"definition-a", "definition-b"} {
		go func(id string) {
			done <- service.Submit(context.Background(), RoomWorkloadDefinition[string]{ID: id, RoomID: "room-1",
				OfferExpiresAt: now.Add(time.Minute), Workload: id})
		}(id)
	}
	for range 2 {
		select {
		case <-provisioner.started:
		case <-time.After(time.Second):
			close(provisioner.release)
			t.Fatal("an independent source was blocked by another definition")
		}
	}
	close(provisioner.release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"definition-a", "definition-b"} {
		record, ok := store.Get(id)
		if !ok || record.Lifecycle != "running" {
			t.Fatalf("%s record=%+v ok=%v", id, record, ok)
		}
	}
}

func TestTargetRedemptionConcurrencyIsBounded(t *testing.T) {
	now := time.Now().UTC()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
		Status: "active", Capabilities: []string{"room.media"}, Total: domain.Resources{Connections: 1, Streams: 1},
		Available: domain.Resources{Connections: 1, Streams: 1}, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, immediateControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher,
		NewMemoryStore[string, string, string, string, string, string](), manyTargetStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	provisioner := &boundedProvisioner{allStarted: make(chan struct{}), release: make(chan struct{})}
	service.RegisterProvisioner(provisioner)
	done := make(chan error, 1)
	go func() {
		done <- service.Submit(context.Background(), RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1",
			OfferExpiresAt: now.Add(time.Minute), Workload: "definition-1"})
	}()
	select {
	case <-provisioner.allStarted:
	case <-time.After(time.Second):
		close(provisioner.release)
		t.Fatal("bounded redemptions did not run concurrently")
	}
	if peak := provisioner.peak.Load(); peak > maxRoomPathRedemptions {
		close(provisioner.release)
		t.Fatalf("too many concurrent redemptions: %d", peak)
	}
	close(provisioner.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if peak := provisioner.peak.Load(); peak > maxRoomPathRedemptions {
		t.Fatalf("too many concurrent redemptions: %d", peak)
	}
}

func TestCancelDoesNotHoldWorkloadLockWhileCancellingDispatch(t *testing.T) {
	now := time.Now().UTC()
	control := &blockingCancelControl{started: make(chan struct{}), release: make(chan struct{})}
	dispatchStore := dispatch.NewMemoryStore()
	dispatcher := testDispatcher(t, now, control, dispatchStore)
	spec := domain.Spec{WorkloadID: "workload-1", AttemptID: "attempt-1"}
	if err := dispatchStore.Put(dispatch.Record{
		Source:      dispatch.SourceRoomMedia,
		ExternalID:  "definition-1/unit-1",
		WorkloadKey: spec.Key(),
		WorkerID:    "worker-1",
		State:       dispatch.StateCommitted,
		Spec:        spec,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatal(err)
	}

	store := NewMemoryStore[string, string, string, string, string, string]()
	if err := store.Put(Record[string, string, string, string, string, string]{
		Definition: RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1"},
		Attempts: map[string]RoomAttempt[string, string, string, string, string]{
			"unit-1": {State: AttemptDispatched, WorkloadKey: spec.Key()},
		},
	}); err != nil {
		t.Fatal(err)
	}
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, stringStrategy{})
	if err != nil {
		t.Fatal(err)
	}

	cancelDone := make(chan error, 1)
	go func() {
		cancelDone <- service.Cancel(context.Background(), "definition-1", "publisher disconnected")
	}()
	select {
	case <-control.started:
	case <-time.After(time.Second):
		t.Fatal("dispatch cancellation did not start")
	}
	lockAvailable := make(chan struct{})
	go func() {
		unlock := service.locks.Lock("definition-1")
		unlock()
		close(lockAvailable)
	}()
	select {
	case <-lockAvailable:
	case <-time.After(time.Second):
		close(control.release)
		t.Fatal("workload lock remained held during dispatch cancellation")
	}

	close(control.release)
	if err := <-cancelDone; err != nil {
		t.Fatal(err)
	}
	record, ok := store.Get("definition-1")
	if !ok || record.Lifecycle != "cancelled" || record.Attempts["unit-1"].State != AttemptCancelled {
		t.Fatalf("record=%+v ok=%v", record, ok)
	}
}

func TestRepeatedTerminalResultIsDeliveredOnce(t *testing.T) {
	now := time.Now().UTC()
	store := NewMemoryStore[string, string, string, string, string, string]()
	if err := store.Put(Record[string, string, string, string, string, string]{
		Definition: RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1"},
		Attempts: map[string]RoomAttempt[string, string, string, string, string]{
			"unit-1": {State: AttemptDispatched, WorkloadKey: "workload-1/attempt-1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }},
		testDispatcher(t, now, immediateControl{}, dispatch.NewMemoryStore()), store, terminalStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	sink := &countingResultSink{}
	service.RegisterSink(sink)
	for range 2 {
		if err := service.DeliverResult(context.Background(), dispatch.Record{WorkloadKey: "workload-1/attempt-1"},
			domain.Result{State: domain.StateCompleted, CompletedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if sink.count != 1 {
		t.Fatalf("terminal result was delivered %d times", sink.count)
	}
}

func TestFailedWorkerLosesRoomPlacementPreference(t *testing.T) {
	for _, failure := range []string{"result", "progress"} {
		t.Run(failure, func(t *testing.T) {
			service, store := placementService(t, "worker-a", "worker-b")
			failed := submitPlaced(t, service, store, "definition-1", "worker-a")
			failWorker(t, service, failed, failure)
			submitPlaced(t, service, store, "definition-2", "worker-b")
		})
	}
	t.Run("only compatible Worker", func(t *testing.T) {
		service, store := placementService(t, "worker-a")
		failed := submitPlaced(t, service, store, "definition-1", "worker-a")
		failWorker(t, service, failed, "result")
		submitPlaced(t, service, store, "definition-2", "worker-a")
	})
}

func TestExpiredAndCancelledRoomAttemptsKeepHealthyWorkerPlacement(t *testing.T) {
	for _, state := range []domain.State{domain.StateExpired, domain.StateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			service, store := placementService(t, "worker-a", "worker-b")
			key := submitPlaced(t, service, store, "definition-1", "worker-a")
			if err := service.DeliverResult(context.Background(), dispatch.Record{WorkloadKey: key},
				domain.Result{State: state, ErrorCode: "lease_expired", ErrorMessage: "direct room message session expired"}); err != nil {
				t.Fatal(err)
			}
			submitPlaced(t, service, store, "definition-2", "worker-a")
		})
	}
}

func placementService(t *testing.T, workers ...string) (*RoomWorkloadService[string, string, string, string, string, string, string],
	*MemoryStore[string, string, string, string, string, string]) {
	t.Helper()
	now := time.Now().UTC()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for index, workerID := range workers {
		if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: workerID,
			NodeID: "node-" + workerID, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		available := domain.Resources{Connections: 4, Streams: 4, BandwidthMbps: int64(1000 - 100*index)}
		if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: workerID, NodeID: "node-" + workerID,
			Status: "active", Capabilities: []string{"room.media"}, Total: available, Available: available, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, immediateControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore[string, string, string, string, string, string]()
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher, store, rejectingProgressStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(immediateProvisioner{})
	return service, store
}

func submitPlaced(t *testing.T, service *RoomWorkloadService[string, string, string, string, string, string, string],
	store *MemoryStore[string, string, string, string, string, string], definitionID, workerID string) string {
	t.Helper()
	if err := service.Submit(context.Background(), RoomWorkloadDefinition[string]{ID: definitionID, RoomID: "room-1",
		OfferExpiresAt: time.Now().Add(time.Minute), Workload: "definition"}); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(definitionID)
	if attempt := record.Attempts["unit-1"]; attempt.WorkerID != workerID {
		t.Fatalf("%s placed on %q, want %q", definitionID, attempt.WorkerID, workerID)
	}
	return record.Attempts["unit-1"].WorkloadKey
}

func failWorker(t *testing.T, service *RoomWorkloadService[string, string, string, string, string, string, string], key, failure string) {
	t.Helper()
	task := dispatch.Record{WorkloadKey: key}
	if failure == "progress" {
		if err := service.DeliverProgress(context.Background(), task, domain.Progress{State: domain.StateRunning}); err == nil {
			t.Fatal("invalid progress was accepted")
		}
		return
	}
	if err := service.DeliverResult(context.Background(), task, domain.Result{State: domain.StateFailed}); err != nil {
		t.Fatal(err)
	}
}

type rejectingProgressStrategy struct{ independentStrategy }

func (rejectingProgressStrategy) ValidateProgress(RoomWorkloadDefinition[string], RoomAttempt[string, string, string, string, string], domain.Progress) (string, error) {
	return "", fmt.Errorf("invalid Worker runtime")
}

type immediateProvisioner struct{}

func (immediateProvisioner) Redeem(_ context.Context, request RedemptionRequest[string, string, string, string]) (string, error) {
	return "credential-" + request.Path.ID, nil
}

func testDispatcher(t *testing.T, now time.Time, control dispatch.Control, store dispatch.Store) *dispatch.Service {
	t.Helper()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	service, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, control, store)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

type blockingCancelControl struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

type immediateControl struct{}

type blockingCommitControl struct {
	immediateControl
	started chan struct{}
	release chan struct{}
}

func (c *blockingCommitControl) Commit(context.Context, string, domain.Commit) error {
	close(c.started)
	<-c.release
	return nil
}

func (immediateControl) Connected(string) bool { return true }
func (immediateControl) Offer(_ context.Context, _ string, spec domain.Spec) (runtime.Decision, error) {
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (immediateControl) Commit(context.Context, string, domain.Commit) error     { return nil }
func (immediateControl) Cancel(context.Context, string, string, string) error    { return nil }
func (immediateControl) UpsertCircuit(context.Context, circuit.Plan) error       { return nil }
func (immediateControl) RevokeCircuit(context.Context, circuit.Revocation) error { return nil }

type parallelProvisioner struct {
	started    atomic.Int32
	allStarted chan struct{}
	release    chan struct{}
}

type blockingSourceProvisioner struct {
	started chan string
	release chan struct{}
}

func (p *blockingSourceProvisioner) Redeem(_ context.Context, request RedemptionRequest[string, string, string, string]) (string, error) {
	if request.Path.ID == "source" {
		p.started <- request.Definition.ID
		<-p.release
	}
	return "credential-" + request.Path.ID, nil
}

type independentStrategy struct{ parallelStrategy }

type manyTargetStrategy struct{ independentStrategy }

func (manyTargetStrategy) Paths(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) (RoomPath[string, string], []RoomPath[string, string], error) {
	targets := make([]RoomPath[string, string], 64)
	for index := range targets {
		targets[index].ID = fmt.Sprintf("target-%d", index)
	}
	return RoomPath[string, string]{ID: "source"}, targets, nil
}

type boundedProvisioner struct {
	active     atomic.Int32
	peak       atomic.Int32
	once       sync.Once
	allStarted chan struct{}
	release    chan struct{}
}

func (p *boundedProvisioner) Redeem(_ context.Context, request RedemptionRequest[string, string, string, string]) (string, error) {
	if request.Path.ID == "source" {
		return "credential-source", nil
	}
	active := p.active.Add(1)
	for {
		peak := p.peak.Load()
		if active <= peak || p.peak.CompareAndSwap(peak, active) {
			break
		}
	}
	if active == maxRoomPathRedemptions {
		p.once.Do(func() { close(p.allStarted) })
	}
	<-p.release
	p.active.Add(-1)
	return "credential-" + request.Path.ID, nil
}

type terminalStrategy struct{ stringStrategy }

func (terminalStrategy) Aggregate(RoomWorkloadDefinition[string], map[string]RoomAttempt[string, string, string, string, string]) (string, bool) {
	return "complete", true
}

type countingResultSink struct{ count int }

func (s *countingResultSink) DeliverRoomWorkloadResult(context.Context, string) error {
	s.count++
	return nil
}

func (independentStrategy) BuildWorkerSpec(definition RoomWorkloadDefinition[string], _ RoomAttempt[string, string, string, string, string], now time.Time) (domain.Spec, error) {
	return domain.Spec{WorkloadID: definition.ID, AttemptID: "attempt-1", Kind: domain.KindRoomMedia,
		Class: domain.ClassSession, RequiredCapabilities: []string{"room.media"}, Resources: domain.Resources{Connections: 1, Streams: 1},
		Lease: domain.Lease{OfferExpiresAt: now.Add(time.Minute)}}, nil
}

func (p *parallelProvisioner) Redeem(_ context.Context, request RedemptionRequest[string, string, string, string]) (string, error) {
	if request.Path.ID == "source" {
		return "credential-source", nil
	}
	if p.started.Add(1) == 3 {
		close(p.allStarted)
	}
	<-p.release
	return "credential-" + request.Path.ID, nil
}

type parallelStrategy struct{ stringStrategy }

func (parallelStrategy) ExecutionUnits(RoomWorkloadDefinition[string]) ([]RoomExecutionUnit[string], error) {
	return []RoomExecutionUnit[string]{{ID: "unit-1", Unit: "unit"}}, nil
}
func (parallelStrategy) Paths(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) (RoomPath[string, string], []RoomPath[string, string], error) {
	return RoomPath[string, string]{ID: "source"}, []RoomPath[string, string]{{ID: "target-1"}, {ID: "target-2"}, {ID: "target-3"}}, nil
}
func (parallelStrategy) RequiredCapabilities(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) []string {
	return []string{"room.media"}
}
func (parallelStrategy) Resources(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) domain.Resources {
	return domain.Resources{Connections: 1, Streams: 1}
}
func (parallelStrategy) BuildWorkerSpec(_ RoomWorkloadDefinition[string], _ RoomAttempt[string, string, string, string, string], now time.Time) (domain.Spec, error) {
	return domain.Spec{WorkloadID: "worker-workload", AttemptID: "attempt-1", Kind: domain.KindRoomMedia,
		Class: domain.ClassSession, RequiredCapabilities: []string{"room.media"}, Resources: domain.Resources{Connections: 1, Streams: 1},
		Lease: domain.Lease{OfferExpiresAt: now.Add(time.Minute)}}, nil
}

func (c *blockingCancelControl) Connected(string) bool { return true }
func (c *blockingCancelControl) Offer(_ context.Context, _ string, spec domain.Spec) (runtime.Decision, error) {
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (c *blockingCancelControl) Commit(context.Context, string, domain.Commit) error { return nil }
func (c *blockingCancelControl) Cancel(context.Context, string, string, string) error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return nil
}
func (c *blockingCancelControl) UpsertCircuit(context.Context, circuit.Plan) error { return nil }
func (c *blockingCancelControl) RevokeCircuit(context.Context, circuit.Revocation) error {
	return nil
}

type stringStrategy struct{}

func (stringStrategy) ValidateDefinition(RoomWorkloadDefinition[string], time.Time) error { return nil }
func (stringStrategy) SameDefinition(left, right string) bool                             { return left == right }
func (stringStrategy) ExecutionUnits(RoomWorkloadDefinition[string]) ([]RoomExecutionUnit[string], error) {
	return nil, nil
}
func (stringStrategy) Paths(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) (RoomPath[string, string], []RoomPath[string, string], error) {
	return RoomPath[string, string]{}, nil, nil
}
func (stringStrategy) RequiredCapabilities(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) []string {
	return nil
}
func (stringStrategy) Resources(RoomWorkloadDefinition[string], RoomExecutionUnit[string]) domain.Resources {
	return domain.Resources{}
}
func (stringStrategy) ValidateCredential(RoomPath[string, string], string, time.Time) error {
	return nil
}
func (stringStrategy) BuildWorkerSpec(RoomWorkloadDefinition[string], RoomAttempt[string, string, string, string, string], time.Time) (domain.Spec, error) {
	return domain.Spec{}, nil
}
func (stringStrategy) ValidateProgress(RoomWorkloadDefinition[string], RoomAttempt[string, string, string, string, string], domain.Progress) (string, error) {
	return "", nil
}
func (stringStrategy) ValidateResult(RoomWorkloadDefinition[string], RoomAttempt[string, string, string, string, string], domain.Result) (string, error) {
	return "", nil
}
func (stringStrategy) Aggregate(RoomWorkloadDefinition[string], map[string]RoomAttempt[string, string, string, string, string]) (string, bool) {
	return "", false
}
func (stringStrategy) DispatchSource() dispatch.Source { return dispatch.SourceRoomMedia }

type rejectingOfferControl struct {
	immediateControl
	offers atomic.Int32
}

func (c *rejectingOfferControl) Offer(_ context.Context, _ string, spec domain.Spec) (runtime.Decision, error) {
	c.offers.Add(1)
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Reason: "insufficient resource capacity"}, nil
}

func TestWorkerAdmissionRejectionEndsTheDefinition(t *testing.T) {
	now := time.Now().UTC()
	workerRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := workerRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
		Status: "active", Capabilities: []string{"room.media"}, Total: domain.Resources{Connections: 1, Streams: 1},
		Available: domain.Resources{Connections: 1, Streams: 1}, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	control := &rejectingOfferControl{}
	dispatcher, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }},
		workerRegistry, control, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewRoomWorkloadService(Config{Now: func() time.Time { return now }}, dispatcher,
		NewMemoryStore[string, string, string, string, string, string](), parallelStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	service.RegisterProvisioner(immediateProvisioner{})
	err = service.Submit(context.Background(), RoomWorkloadDefinition[string]{ID: "definition-1", RoomID: "room-1",
		OfferExpiresAt: now.Add(time.Minute), Workload: "definition"})
	if !errors.Is(err, dispatch.ErrAdmissionRejected) {
		t.Fatalf("submit: %v, want the Worker's admission rejection", err)
	}
	if err := service.Cancel(context.Background(), "definition-1", "refused by its Worker"); err != nil {
		t.Fatal(err)
	}
	record, ok := service.Record("definition-1")
	if !ok || record.Lifecycle != "cancelled" {
		t.Fatalf("record %+v, want it cancelled", record)
	}
	for _, attempt := range record.Attempts {
		if attempt.State != AttemptCancelled {
			t.Fatalf("attempt %+v, want it cancelled", attempt)
		}
	}
	service.Replay(context.Background())
	if offers := control.offers.Load(); offers != 1 {
		t.Fatalf("%d Worker offers, want the refused one only", offers)
	}
}
