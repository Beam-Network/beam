package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestDispatchPersistsLifecycleAndDeliversResult(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	store := NewMemoryStore()
	service := newTestService(t, now, control, store)
	sink := &fakeSink{}
	service.RegisterSink(SourceStudio, sink)
	beforeCommit := false

	record, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio,
		ExternalID: "studio-event", Spec: testSpec(now), BeforeCommit: func(_ context.Context, reserved Record) error {
			beforeCommit = reserved.State == StateReserved && control.offers == 1 && control.commits == 0
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if !beforeCommit || record.State != StateCommitted || record.WorkerID != "worker-1" {
		t.Fatalf("record=%+v before_commit=%v", record, beforeCommit)
	}
	if control.offers != 1 || control.commits != 1 {
		t.Fatalf("offers=%d commits=%d", control.offers, control.commits)
	}

	result := domain.Result{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateCompleted,
		Outputs: map[string]string{"artifact": "artifact-1"}, CompletedAt: now.Add(time.Second)}
	if err := service.HandleResult(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	records := service.Records()
	if len(records) != 1 || records[0].State != StateCompleted || !records[0].UpstreamDelivered || sink.calls != 1 {
		t.Fatalf("records=%+v sink_calls=%d", records, sink.calls)
	}
	if err := service.HandleResult(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	if sink.calls != 1 {
		t.Fatalf("duplicate result was delivered %d times", sink.calls)
	}
}

func TestDispatchResumesReservedTaskAfterRestart(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	store := NewMemoryStore()
	spec := testSpec(now)
	spec.Identity = domain.Identity{OrchestratorID: "orchestrator-1", WorkerID: "worker-1", NodeID: "node-1"}
	if err := store.Put(Record{Source: SourceStudio, ExternalID: "studio-event", WorkloadKey: spec.Key(),
		WorkerID: "worker-1", State: StateReserved, Spec: spec, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, now, control, store)
	record, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio, ExternalID: "studio-event", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	if record.State != StateCommitted || control.offers != 1 || control.commits != 1 {
		t.Fatalf("record=%+v offers=%d commits=%d", record, control.offers, control.commits)
	}
}

func TestResultIsReplayedUntilAuthorityAcknowledges(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	service := newTestService(t, now, control, NewMemoryStore())
	sink := &fakeSink{err: errors.New("authority unavailable")}
	service.RegisterSink(SourceStudio, sink)
	if _, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio,
		ExternalID: "studio-event", Spec: testSpec(now)}); err != nil {
		t.Fatal(err)
	}
	result := domain.Result{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateCompleted, CompletedAt: now}
	if err := service.HandleResult(context.Background(), result); err == nil {
		t.Fatal("expected initial authority failure")
	}
	if service.Records()[0].UpstreamDelivered {
		t.Fatal("failed delivery was marked acknowledged")
	}
	sink.err = nil
	service.ReplayResults(context.Background())
	if !service.Records()[0].UpstreamDelivered || sink.calls != 2 {
		t.Fatalf("record=%+v calls=%d", service.Records()[0], sink.calls)
	}
}

func TestTerminalResultDispositionIsRecordedWithoutReplay(t *testing.T) {
	now := time.Now().UTC()
	control := &fakeControl{connected: true}
	service := newTestService(t, now, control, NewMemoryStore())
	sink := &fakeSink{err: TerminalDelivery(errors.New("BeamCore rejected result"))}
	service.RegisterSink(SourceStudio, sink)
	if _, err := service.Dispatch(context.Background(), DispatchRequest{Source: SourceStudio,
		ExternalID: "studio-event", Spec: testSpec(now)}); err != nil {
		t.Fatal(err)
	}
	result := domain.Result{WorkloadID: "workload-1", AttemptID: "attempt-1", State: domain.StateCompleted, CompletedAt: now}
	if err := service.HandleResult(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	record := service.Records()[0]
	if !record.UpstreamDelivered || record.UpstreamError != "BeamCore rejected result" || sink.calls != 1 {
		t.Fatalf("record=%+v calls=%d", record, sink.calls)
	}
	service.ReplayResults(context.Background())
	if sink.calls != 1 {
		t.Fatalf("terminal result was replayed %d times", sink.calls)
	}
}

func TestFileStoreReopensDurableTask(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orchestrator", "tasks.json")
	store, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	spec := testSpec(now)
	spec.WorkloadID = "tunnel-1"
	record := Record{Source: SourceTunnel, ExternalID: "assignment-1", WorkloadKey: "tunnel-1/attempt-1",
		State: StateReceived, Spec: spec, CreatedAt: now, UpdatedAt: now}
	if err := store.Put(record); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded, ok := reopened.Get(record.WorkloadKey)
	if !ok || loaded.ExternalID != record.ExternalID || loaded.State != StateReceived {
		t.Fatalf("loaded=%+v ok=%v", loaded, ok)
	}
}

func newTestService(t *testing.T, now time.Time, control *fakeControl, store Store) *Service {
	t.Helper()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator-1", Hotkey: "hotkey-1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator-1", WorkerID: "worker-1",
		NodeID: "node-1", Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker-1", NodeID: "node-1",
		Status: "active", Capabilities: []string{"action.execute"}, ObservedAt: now,
		Available: domain.Resources{CPUMillis: 4000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30}}, now); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Config{OrchestratorID: "orchestrator-1", Now: func() time.Time { return now }}, orchestratorRegistry, control, store)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func testSpec(now time.Time) domain.Spec {
	return domain.Spec{WorkloadID: "workload-1", AttemptID: "attempt-1", Kind: domain.KindActionExecute,
		Class: domain.ClassJob, Source: domain.Source{System: "studio", Reference: "task-1"},
		RequiredCapabilities: []string{"action.execute"}, Resources: domain.Resources{CPUMillis: 100, MemoryBytes: 1 << 20},
		Lease: domain.Lease{OfferExpiresAt: now.Add(time.Minute)}, Payload: []byte(`{}`)}
}

type fakeControl struct {
	connected    bool
	disconnected map[string]bool
	offers       int
	commits      int
	offeredTo    []string
	cancels      []string
	lastCommit   domain.Commit

	cancelErr error
}

func (c *fakeControl) Connected(workerID string) bool {
	return c.connected && !c.disconnected[workerID]
}
func (c *fakeControl) Offer(_ context.Context, workerID string, spec domain.Spec) (runtime.Decision, error) {
	c.offers++
	c.offeredTo = append(c.offeredTo, workerID)
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}
func (c *fakeControl) Commit(_ context.Context, _ string, commit domain.Commit) error {
	c.commits++
	c.lastCommit = commit
	return nil
}
func (c *fakeControl) Cancel(_ context.Context, workerID, workloadID, attemptID string) error {
	if c.cancelErr != nil {
		return c.cancelErr
	}
	c.cancels = append(c.cancels, workerID+" "+workloadID+"/"+attemptID)
	return nil
}
func (c *fakeControl) UpsertCircuit(context.Context, circuit.Plan) error { return nil }
func (c *fakeControl) RevokeCircuit(context.Context, circuit.Revocation) error {
	return nil
}

type fakeSink struct {
	calls int
	err   error
}

func (s *fakeSink) DeliverResult(context.Context, Record, domain.Result) error {
	s.calls++
	return s.err
}

func TestCommitKeepsARoomMediaLeaseBeyondAssignmentTTL(t *testing.T) {
	now := time.Now().UTC()
	for _, test := range []struct {
		name   string
		source Source
		lease  time.Duration
		want   time.Duration
	}{
		{"room media, 23 h lease", SourceRoomMedia, 23 * time.Hour, 23 * time.Hour},
		{"room media, lease within the TTL", SourceRoomMedia, 10 * time.Minute, 10 * time.Minute},
		{"studio, 23 h lease", SourceStudio, 23 * time.Hour, time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			control := &fakeControl{connected: true}
			service := newTestService(t, now, control, NewMemoryStore())
			spec := testSpec(now)
			spec.Lease.AssignmentExpiresAt = now.Add(test.lease)
			record, err := service.Dispatch(context.Background(), DispatchRequest{Source: test.source, ExternalID: "event-1", Spec: spec})
			if err != nil {
				t.Fatal(err)
			}
			want := now.Add(test.want)
			if !control.lastCommit.AssignmentExpiresAt.Equal(want) || !record.AssignmentExpiresAt.Equal(want) {
				t.Fatalf("committed until %s (record %s), want %s", control.lastCommit.AssignmentExpiresAt, record.AssignmentExpiresAt, want)
			}
		})
	}
}
