package roomworkloads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func panicIn(manager *Manager, edge string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer manager.RecoverMediaPanic(edge)
		panic(edge + " broke")
	}()
	<-done
}

func awaitRunning(t *testing.T, manager *Manager) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !manager.MediaRunning() {
		if time.Now().After(deadline) {
			t.Fatal("media not started again")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPanicAfterStopMediaKeepsMediaStopped(t *testing.T) {
	manager, _ := newMediaTestManager()
	manager.mediaNodes.restartPolicy.minBackoff = 20 * time.Millisecond
	manager.StopMedia()
	panicIn(manager, "capacity reports")
	time.Sleep(60 * time.Millisecond)
	if manager.MediaRunning() {
		t.Fatal("a panic after StopMedia started media again")
	}
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}

	panicIn(manager, "capacity reports")
	manager.StopMedia()
	time.Sleep(60 * time.Millisecond)
	if manager.MediaRunning() {
		t.Fatal("a self-restart overrode StopMedia")
	}
}

func TestPanicOfAStoppedOrReplacedStartIsOnlyLogged(t *testing.T) {
	manager, _ := newMediaTestManager()
	var told atomic.Int32
	manager.OnMediaPanic(func(*MediaPanic) { told.Add(1) })
	nodes := manager.mediaNodes
	old := nodes.current()
	manager.StopMedia()
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	nodes.contain(old, "upstream sender", "late panic of the replaced start")
	if told.Load() != 0 || !manager.MediaRunning() {
		t.Fatalf("a panic of a replaced start: told %d, running %v", told.Load(), manager.MediaRunning())
	}
	manager.StopMedia()
	panicIn(manager, "capacity reports")
	if told.Load() != 0 {
		t.Fatal("the handler was told of a panic of a stopped start")
	}
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	panicIn(manager, "capacity reports")
	if told.Load() != 1 || manager.MediaRunning() {
		t.Fatalf("a panic of the running start: told %d, running %v", told.Load(), manager.MediaRunning())
	}
}

func TestRepeatedMediaPanicsQuarantineMedia(t *testing.T) {
	manager, _ := newMediaTestManager()
	nodes := manager.mediaNodes
	nodes.restartPolicy.minBackoff = 5 * time.Millisecond
	for range mediaPanicQuarantine - 1 {
		panicIn(manager, "capacity reports")
		awaitRunning(t, manager)
	}
	panicIn(manager, "capacity reports")
	time.Sleep(100 * time.Millisecond)
	if manager.MediaRunning() {
		t.Fatalf("media started again after %d panics within %s", mediaPanicQuarantine, mediaPanicWindow)
	}
	if err := manager.StartMedia(); err != nil || !manager.MediaRunning() {
		t.Fatalf("StartMedia after the quarantine: %v", err)
	}
	nodes.lifeMu.Lock()
	cleared := len(nodes.panics) == 0
	nodes.lifeMu.Unlock()
	if !cleared {
		t.Fatal("StartMedia kept the panic history")
	}
}

func TestMediaPanicBackoffDoublesUpToItsCap(t *testing.T) {
	nodes := newMediaNodes(nil, time.Now)
	nodes.restartPolicy = mediaRestartPolicy{minBackoff: time.Second, maxBackoff: 5 * time.Second, quarantine: 6, window: time.Hour}
	var got []time.Duration
	for range 6 {
		backoff, quarantined := nodes.recordPanicLocked()
		if quarantined {
			break
		}
		got = append(got, backoff)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	if !slices.Equal(got, want) {
		t.Fatalf("backoffs %v, want %v then a quarantine", got, want)
	}

	nodes.restartPolicy.window = time.Nanosecond
	time.Sleep(time.Millisecond)
	if backoff, quarantined := nodes.recordPanicLocked(); quarantined || backoff != time.Second {
		t.Fatalf("after the window: %s, quarantined %v", backoff, quarantined)
	}
}

func TestAMessageWhoseSendPanicsTwiceIsDropped(t *testing.T) {
	manager, _ := newMediaTestManager()
	panics := make(chan *MediaPanic, 4)
	manager.OnMediaPanic(func(report *MediaPanic) { panics <- report })
	upstream := manager.mediaNodes.upstream
	enqueueUsage(t, upstream, "1")
	enqueueUsage(t, upstream, "2")
	var poisoned atomic.Int32
	sent := make(chan string, 4)
	send := func(_ context.Context, _ string, payload json.RawMessage) error {
		if string(payload) == `{"sequence":1}` {
			poisoned.Add(1)
			panic("poison message")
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
	awaitPanic(t, panics, "upstream sender")
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	awaitPanic(t, panics, "upstream sender")
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	select {
	case payload := <-sent:
		if payload != `{"sequence":2}` {
			t.Fatalf("sent %s", payload)
		}
	case <-ctx.Done():
		t.Fatal("the message behind the dropped one was not sent")
	}
	cancel()
	<-stopped
	if poisoned.Load() != mediaSendPanicLimit || upstreamMessages(upstream) != 0 {
		t.Fatalf("poison message sent %d times, %d messages left", poisoned.Load(), upstreamMessages(upstream))
	}
}

type recordingMediaWorkers struct {
	mu   sync.Mutex
	sent []string
}

func (w *recordingMediaWorkers) SendMediaControl(workerID, messageType string, payload json.RawMessage) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sent = append(w.sent, workerID+" "+messageType+" "+string(payload))
	return nil
}

func (*recordingMediaWorkers) MediaCapable(string) bool { return true }

func (w *recordingMediaWorkers) messages() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.sent)
}

func TestPendingTopologyUpdateIsDeliveredAfterARestart(t *testing.T) {
	manager, store := newMediaTestManager()
	putRelayNode(t, store, "worker-1", bytes.Repeat([]byte{7}, 32))
	nodes := manager.mediaNodes
	life := nodes.current()
	now := time.Now()
	key := attemptKey("mwl_msn_1_relay-1_g1", "unit-1", 1, 1)
	life.withTopologies(func() {
		life.topologies[key] = &pendingTopology{payload: json.RawMessage(`{"revision":3}`), epoch: 1, revision: 3, nodeID: "relay-1",
			sessionID: "msn_1", keptAt: now, expires: now.Add(time.Minute)}
		life.topologyBytes = len(`{"revision":3}`)
	})
	manager.StopMedia()
	workers := &recordingMediaWorkers{}
	manager.RegisterMediaWorkers(workers)
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	want := "worker-1 " + mediacontracts.TopologyUpdateType + ` {"revision":3}`
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(workers.messages(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("handed-over update not delivered: %v", workers.messages())
		}
		time.Sleep(20 * time.Millisecond)
	}
	next := nodes.current()
	delivered := false
	next.withTopologies(func() { delivered = next.topologies[key] != nil && next.topologies[key].delivered })
	if !delivered {
		t.Fatal("the delivered update is not marked delivered in the new start")
	}
}

func TestMediaDrainStateSurvivesAMissingFileAndAFailedWrite(t *testing.T) {
	manager, _ := newMediaTestManager()
	drainPath := filepath.Join(t.TempDir(), "media-drain.json")
	if err := manager.ConfigureMedia(DefaultMediaPolicy(), drainPath); err != nil {
		t.Fatal(err)
	}
	if err := manager.DrainMediaWorker("worker-1", true); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(drainPath); err != nil {
		t.Fatal(err)
	}
	manager.StopMedia()
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	if drained := manager.MediaDrainingWorkers(); !slices.Equal(drained, []string{"worker-1"}) {
		t.Fatalf("drained Workers after a start without the file: %v", drained)
	}

	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	manager.mediaNodes.mu.Lock()
	manager.mediaNodes.drainPath = filepath.Join(blocker, "media-drain.json")
	manager.mediaNodes.mu.Unlock()
	if err := manager.DrainMediaWorker("worker-2", true); err == nil {
		t.Fatal("a drain the file cannot keep was accepted")
	}
	if drained := manager.MediaDrainingWorkers(); !slices.Equal(drained, []string{"worker-1"}) {
		t.Fatalf("a failed drain changed memory: %v", drained)
	}
}

func TestStateLostResultWaitsWhileMediaIsStopped(t *testing.T) {
	manager, _ := newMediaTestManager()
	nodes := manager.mediaNodes
	event := MediaMessage{Type: mediacontracts.SessionEventType, Payload: json.RawMessage(`{}`), expires: time.Now().Add(time.Hour),
		describe: "recording_failed"}
	if err := nodes.upstream.enqueue("event\x00wl-1\x00package-1", "worker-1", false, event); err != nil {
		t.Fatal(err)
	}
	result := contracts.RoomGenericResult{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-1", Kind: domain.KindRoomMedia,
		UnitID: "unit-1", Epoch: 1, Attempt: 1}, Failures: []contracts.RoomWorkloadFailure{{Code: contracts.MediaPackagerStateLost}}}
	manager.StopMedia()
	if err := manager.awaitMediaEvents(context.Background(), result); !errors.Is(err, ErrMediaStopped) {
		t.Fatalf("state-lost result while stopped: %v", err)
	}
	if len(nodes.current().resultHolds) != 0 {
		t.Fatal("a hold started while media is stopped")
	}
	if err := manager.StartMedia(); err != nil {
		t.Fatal(err)
	}
	if err := manager.awaitMediaEvents(context.Background(), result); err == nil || errors.Is(err, ErrMediaStopped) {
		t.Fatalf("state-lost result after the start: %v", err)
	}
}

func TestAPanicOfTheSelfRestartIsRecoveredAndRetried(t *testing.T) {
	manager, _ := newMediaTestManager()
	nodes := manager.mediaNodes
	nodes.restartPolicy.minBackoff = 5 * time.Millisecond
	var armed atomic.Bool
	nodes.now = func() time.Time {
		if armed.CompareAndSwap(true, false) {
			panic("clock broke during the start")
		}
		return time.Now()
	}
	panicIn(manager, "capacity reports")

	armed.Store(true)
	awaitRunning(t, manager)
	if armed.Load() {
		t.Fatal("the self-restart never read the clock")
	}
	nodes.lifeMu.Lock()
	panics := len(nodes.panics)
	nodes.lifeMu.Unlock()
	if panics != 2 {
		t.Fatalf("%d panics counted, want the media panic and the restart's", panics)
	}
}
