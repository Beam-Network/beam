package roomworkloads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/roomworkload"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type mediaMemoryStore = roomworkload.MemoryStore[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails],
	contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails], contracts.RoomPathIntent, contracts.RoomPathLease,
	contracts.RoomGenericProgress, contracts.MediaResultDetails]

func newMediaTestManager() (*Manager, *mediaMemoryStore) {
	store := roomworkload.NewMemoryStore[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails],
		contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails], contracts.RoomPathIntent, contracts.RoomPathLease,
		contracts.RoomGenericProgress, contracts.MediaResultDetails]()
	nodes := newMediaNodes(nil, time.Now)
	nodes.records = store.List
	return &Manager{now: time.Now, mediaNodes: nodes}, store
}

func putRelayNode(t *testing.T, store *mediaMemoryStore, workerID string, nodeKey []byte) {
	t.Helper()
	now := time.Now().UTC()
	progress, err := json.Marshal(contracts.MediaProgressDetails{Tracks: []contracts.MediaTrackCounters{},
		NodeRuntime: &mediacontracts.NodeRuntime{SchemaVersion: contracts.RoomMediaNodeRuntimeSchema,
			Capability: mediacontracts.RoleCapabilities[mediacontracts.RoleRelay], NodeID: "relay-1", WorkerID: workerID,
			NodeKey: mediacontracts.B64URL(nodeKey), Endpoints: []mediacontracts.TopologyEndpoint{},
			ExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)}})
	if err != nil {
		t.Fatal(err)
	}
	identity := contracts.RoomWorkloadIdentity{WorkloadID: "mwl_msn_1_relay-1_g1", Kind: domain.KindRoomMedia, RoomID: "room-1",
		UnitID: "unit-1", Epoch: 1, Attempt: 1, ExpiresAt: now.Add(time.Hour)}
	details := contracts.MediaUnitDetails{SessionID: "msn_1", Profile: mediacontracts.RoleProfiles[mediacontracts.RoleRelay],
		MediaNodeFields: contracts.MediaNodeFields{NodeID: "relay-1", Role: mediacontracts.RoleRelay}}
	if err := store.Put(mediaRecord{
		Definition: roomworkload.RoomWorkloadDefinition[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]]{
			ID: offerDefinitionID(identity), RoomID: "room-1",
			Workload: contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{Identity: identity, Details: details}},
		Attempts: map[string]roomworkload.RoomAttempt[contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails],
			contracts.RoomPathIntent, contracts.RoomPathLease, contracts.RoomGenericProgress, contracts.MediaResultDetails]{
			"unit-1": {State: roomworkload.AttemptDispatched, WorkerID: workerID,
				Progress: &roomworkload.RoomProgress[contracts.RoomGenericProgress]{ObservedAt: now,
					Progress: contracts.RoomGenericProgress{Identity: identity, Details: progress, At: now}}}},
		Lifecycle: "running", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func enqueueUsage(t *testing.T, upstream *mediaUpstream, sequence string) {
	t.Helper()
	message := MediaMessage{Type: mediacontracts.UsageReportType, Payload: json.RawMessage(`{"sequence":` + sequence + `}`),
		expires: time.Now().Add(MediaUsageReportMaxAge), periodStart: time.Now(), describe: "relay-1 sequence " + sequence}
	if err := upstream.enqueue("usage\x00relay-1", "worker-1", true, message); err != nil {
		t.Fatal(err)
	}
}

func upstreamMessages(upstream *mediaUpstream) int {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	count := 0
	for _, lane := range upstream.lanes {
		count += len(lane.messages)
	}
	return count
}

func TestMediaRestartRebuildsFromWhatIsPersisted(t *testing.T) {
	manager, store := newMediaTestManager()
	nodes := manager.mediaNodes
	drainPath := filepath.Join(t.TempDir(), "media-drain.json")
	if err := manager.ConfigureMedia(DefaultMediaPolicy(), drainPath); err != nil {
		t.Fatal(err)
	}
	if err := manager.DrainMediaWorker("worker-2", true); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{7}, 32)
	putRelayNode(t, store, "worker-1", key)
	if listed := manager.MediaNodes(); len(listed) != 1 || !bytes.Equal(listed[0].nodeKey, key) {
		t.Fatalf("nodes before the restart: %+v", listed)
	}
	before := nodes.current()
	now := time.Now()
	before.reserved["attempt"] = mediaReservation{workerID: "worker-1", role: mediacontracts.RoleRelay, at: now}
	before.reserved["expired"] = mediaReservation{workerID: "worker-1", role: mediacontracts.RoleRelay, at: now.Add(-2 * mediaReservationTTL)}
	before.resultHolds["attempt"] = now
	before.topologies["attempt"] = &pendingTopology{payload: json.RawMessage(`{}`), keptAt: now, expires: now.Add(time.Minute)}
	before.topologies["expired"] = &pendingTopology{payload: json.RawMessage(`{}`), keptAt: now, expires: now.Add(-time.Second)}
	before.topologyBytes = 4
	enqueueUsage(t, nodes.upstream, "1")

	manager.StopMedia()
	manager.StopMedia()
	if manager.MediaRunning() {
		t.Fatal("media runs after StopMedia")
	}
	if _, err := nodes.place(contracts.RoomWorkloadDefinition[contracts.MediaUnitDetails]{}, nil, domain.Resources{}, nil); !errors.Is(err, ErrMediaStopped) {
		t.Fatalf("placement while stopped: %v", err)
	}
	if capabilities := manager.MediaCapabilities(); capabilities != nil {
		t.Fatalf("capabilities while stopped: %v", capabilities)
	}

	if listed := manager.MediaNodes(); len(listed) != 1 {
		t.Fatalf("nodes while stopped: %+v", listed)
	}

	if err := os.WriteFile(drainPath, []byte(`["worker-3"]`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	after := nodes.current()
	if !manager.MediaRunning() || after == before {
		t.Fatal("media did not start again")
	}

	if len(after.resultHolds)+len(after.shapes) != 0 {
		t.Fatalf("derived state kept: %d holds, %d shapes", len(after.resultHolds), len(after.shapes))
	}
	after.placeMu.Lock()
	_, reserved := after.reserved["attempt"]
	reservations := len(after.reserved)
	after.placeMu.Unlock()
	if !reserved || reservations != 1 {
		t.Fatalf("reservations after the restart: %d (unexpired kept: %v)", reservations, reserved)
	}
	var topologies, topologyBytes int
	after.withTopologies(func() {
		_, kept := after.topologies["attempt"]
		topologies, topologyBytes = len(after.topologies), after.topologyBytes
		if !kept {
			topologies = -1
		}
	})
	if topologies != 1 || topologyBytes != 2 {
		t.Fatalf("pending topology updates after the restart: %d (%d bytes)", topologies, topologyBytes)
	}
	listed := manager.MediaNodes()
	if len(listed) != 1 || listed[0].WorkerID != "worker-1" || listed[0].NodeID != "relay-1" || !bytes.Equal(listed[0].nodeKey, key) {
		t.Fatalf("nodes after the restart: %+v", listed)
	}
	if drained := manager.MediaDrainingWorkers(); !slices.Equal(drained, []string{"worker-3"}) {
		t.Fatalf("drained Workers after the restart: %v", drained)
	}
	if count := upstreamMessages(nodes.upstream); count != 1 {
		t.Fatalf("upstream holds %d messages after the restart, want the queued usage report", count)
	}

	if err := manager.StartMedia(); err != nil || nodes.current() != after {
		t.Fatalf("second start: %v", err)
	}
}

func TestMediaStartRefusesAnUnreadableDrainFile(t *testing.T) {
	manager, _ := newMediaTestManager()
	drainPath := filepath.Join(t.TempDir(), "media-drain.json")
	if err := manager.ConfigureMedia(DefaultMediaPolicy(), drainPath); err != nil {
		t.Fatal(err)
	}
	manager.StopMedia()
	if err := os.WriteFile(drainPath, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.StartMedia(); err == nil || manager.MediaRunning() {
		t.Fatalf("start with an unreadable drain file: %v, running %v", err, manager.MediaRunning())
	}
	if err := os.WriteFile(drainPath, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.StartMedia(); err != nil || !manager.MediaRunning() {
		t.Fatalf("start with a fixed drain file: %v", err)
	}
}

func awaitPanic(t *testing.T, panics <-chan *MediaPanic, edge string) *MediaPanic {
	t.Helper()
	select {
	case report := <-panics:
		if report.Edge != edge || len(report.Stack) == 0 {
			t.Fatalf("panic reported at %q (stack %d bytes), want %q", report.Edge, len(report.Stack), edge)
		}
		return report
	case <-time.After(5 * time.Second):
		t.Fatalf("no panic reported at %q", edge)
		return nil
	}
}

func TestPanicInAMediaSendIsContainedAndTheMessageKept(t *testing.T) {
	manager, _ := newMediaTestManager()
	panics := make(chan *MediaPanic, 4)
	manager.OnMediaPanic(func(report *MediaPanic) { panics <- report })
	upstream := manager.mediaNodes.upstream
	enqueueUsage(t, upstream, "1")
	var calls atomic.Int32
	sent := make(chan string, 4)
	send := func(_ context.Context, _ string, payload json.RawMessage) error {
		if calls.Add(1) == 1 {
			panic("send broke")
		}
		sent <- string(payload)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		manager.ForwardMediaUpstream(ctx, send, func(error) bool { return false })
	}()
	if report := awaitPanic(t, panics, "upstream sender"); report.Value != "send broke" {
		t.Fatalf("panic value %v", report.Value)
	}
	if manager.MediaRunning() {
		t.Fatal("media runs after a panic with a handler")
	}
	upstream.mu.Lock()
	lane := upstream.lanes["usage\x00relay-1"]
	kept := lane != nil && len(lane.messages) == 1 && !lane.busy && !lane.notBefore.IsZero()
	upstream.mu.Unlock()
	if !kept {
		t.Fatal("the message whose send panicked is not kept first in its lane with a backoff")
	}

	select {
	case payload := <-sent:
		t.Fatalf("sent %s while media is stopped", payload)
	case <-time.After(1500 * time.Millisecond):
	}
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	select {
	case payload := <-sent:
		if payload != `{"sequence":1}` {
			t.Fatalf("sent %s", payload)
		}
	case <-ctx.Done():
		t.Fatal("the kept message was not sent after the start")
	}
	cancel()
	<-stopped
	if count := upstreamMessages(upstream); count != 0 {
		t.Fatalf("upstream still holds %d messages", count)
	}
}

func TestPanicInTheMediaForwarderIsContained(t *testing.T) {
	manager, _ := newMediaTestManager()
	panics := make(chan *MediaPanic, 4)
	manager.OnMediaPanic(func(report *MediaPanic) { panics <- report })
	nodes := manager.mediaNodes
	var broken atomic.Bool
	nodes.now = func() time.Time {
		if broken.CompareAndSwap(false, true) {
			panic("clock broke")
		}
		return time.Now()
	}
	enqueueUsage(t, nodes.upstream, "1")
	sent := make(chan string, 4)
	send := func(_ context.Context, _ string, payload json.RawMessage) error {
		sent <- string(payload)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		manager.ForwardMediaUpstream(ctx, send, func(error) bool { return false })
	}()
	awaitPanic(t, panics, "upstream forwarder")
	if manager.MediaRunning() {
		t.Fatal("media runs after a panic with a handler")
	}
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sent:
	case <-ctx.Done():
		t.Fatal("nothing sent after the start")
	}
	cancel()
	<-stopped
}

func TestPanicInTheTopologyFlusherRestartsMediaWithoutAHandler(t *testing.T) {
	manager, _ := newMediaTestManager()
	nodes := manager.mediaNodes
	nodes.restartPolicy.minBackoff = 10 * time.Millisecond
	var broken atomic.Bool
	nodes.records = func() []mediaRecord {
		if broken.CompareAndSwap(false, true) {
			panic("records broke")
		}
		return nil
	}
	life := nodes.current()
	now := time.Now()
	life.topologies["attempt"] = &pendingTopology{payload: json.RawMessage(`{}`), keptAt: now, expires: now.Add(time.Minute)}
	nodes.ensureTopologyFlusher(life)
	deadline := time.Now().Add(5 * time.Second)
	for nodes.current() == life {
		if time.Now().After(deadline) {
			t.Fatal("media not started again after the flusher's panic")
		}
		time.Sleep(10 * time.Millisecond)
	}
	next := nodes.current()
	kept := 0
	next.withTopologies(func() { kept = len(next.topologies) })
	if !life.stopped() || !manager.MediaRunning() || kept != 1 {
		t.Fatalf("the panicked start was not replaced (pending updates handed over: %d)", kept)
	}
}

func TestPanicInTheCapacityReportIsContained(t *testing.T) {
	manager, _ := newMediaTestManager()
	panics := make(chan *MediaPanic, 4)
	manager.OnMediaPanic(func(report *MediaPanic) { panics <- report })
	manager.mediaNodes.records = func() []mediaRecord { panic("records broke") }
	report, fingerprint := manager.MediaCapacityReport("hotkey-1", time.Now())
	if report.Type != mediacontracts.CapacityReportType || len(report.Workers) != 0 || fingerprint != "" {
		t.Fatalf("report after a panic: %+v %q", report, fingerprint)
	}
	awaitPanic(t, panics, "capacity report")
	if manager.MediaRunning() {
		t.Fatal("media runs after a panic with a handler")
	}
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer manager.RecoverMediaPanic("capacity reports")
		panic("report loop broke")
	}()
	<-done
	awaitPanic(t, panics, "capacity reports")
	if manager.MediaRunning() {
		t.Fatal("media runs after a contained panic")
	}
}

func TestPanicInAMediaEntryPointIsReturned(t *testing.T) {
	manager, _ := newMediaTestManager()
	panics := make(chan *MediaPanic, 4)
	manager.OnMediaPanic(func(report *MediaPanic) { panics <- report })
	manager.mediaNodes.records = func() []mediaRecord { panic("records broke") }
	payload, err := mediacontracts.MarshalWire(mediacontracts.UsageReportMessage{Type: mediacontracts.UsageReportType,
		SchemaVersion: mediacontracts.UsageReportSchema, WorkloadID: "mwl_msn_1_relay-1_g1", NodeID: "relay-1",
		Report: mediacontracts.SignedEnvelope{Schema: mediacontracts.UsageReportSchema, Payload: "e30", Signature: "c2ln"}})
	if err != nil {
		t.Fatal(err)
	}
	err = manager.HandleWorkerMediaControl("worker-1", mediacontracts.UsageReportType, payload)
	var contained *MediaPanic
	if !errors.As(err, &contained) || contained.Edge != "Worker media control" {
		t.Fatalf("HandleWorkerMediaControl: %v", err)
	}
	awaitPanic(t, panics, "Worker media control")
	if manager.MediaRunning() {
		t.Fatal("media runs after a contained panic")
	}
}

func TestMediaUpstreamRepair(t *testing.T) {
	upstream := newMediaUpstream()
	enqueueUsage(t, upstream, "1")
	enqueueUsage(t, upstream, "2")
	upstream.mu.Lock()
	size := upstream.bytes
	upstream.bytes, upstream.workerBytes["worker-1"] = 1<<30, 1<<30
	upstream.order = append(upstream.order, "gone", "usage\x00relay-1")
	upstream.lanes["idle"] = &mediaLane{key: "idle", workerID: "worker-9"}
	upstream.mu.Unlock()
	upstream.repair()
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if upstream.bytes != size || upstream.workerBytes["worker-1"] != size || len(upstream.workerBytes) != 1 ||
		!slices.Equal(upstream.order, []string{"usage\x00relay-1"}) || upstream.lanes["idle"] != nil {
		t.Fatalf("after repair: %d bytes (want %d), workers %v, order %q", upstream.bytes, size, upstream.workerBytes, upstream.order)
	}
}
