package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/roommediatest"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type fakeFleet struct {
	out       chan wcp.MediaControl
	delivered chan wcp.MediaControl
}

func newFakeFleet() *fakeFleet {
	return &fakeFleet{out: make(chan wcp.MediaControl, 8), delivered: make(chan wcp.MediaControl, 8)}
}
func (f *fakeFleet) Capacity() *mediacontracts.WorkerCapacity {
	return &mediacontracts.WorkerCapacity{WorkerID: "wk_test"}
}
func (f *fakeFleet) Outbound() <-chan wcp.MediaControl { return f.out }
func (f *fakeFleet) Deliver(message wcp.MediaControl) error {
	f.delivered <- message
	return nil
}

type planeHandler struct {
	name    string
	block   bool
	started chan string
}

func (planeHandler) Kind() domain.Kind          { return domain.KindRoomMedia }
func (planeHandler) Validate(domain.Spec) error { return nil }
func (h planeHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	h.started <- h.name
	if h.block {
		<-ctx.Done()
		return domain.Result{}, ctx.Err()
	}
	resumed := "false"
	if delivery.Resumed(ctx) {
		resumed = "true"
	}
	return domain.Result{Outputs: map[string]string{"plane": h.name, "resumed": resumed}}, nil
}

func startPlane(t *testing.T, mp *MediaPlane, handler runtime.Handler, fleet wcp.MediaBinder) (*planeapi.Session, *planeapi.Conn) {
	t.Helper()
	listener, err := planeapi.Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	planeSide := make(chan *planeapi.Conn, 1)
	go func() {
		conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: "media", Secret: listener.Secret()})
		if err != nil {
			close(planeSide)
			return
		}
		planeSide <- conn
		_ = planeapi.Serve(ctx, conn, planeapi.Plane{Handler: handler, Media: fleet})
	}()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := planeapi.NewSession(conn, "media", mp.Hooks())
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	<-session.Ready()
	return session, <-planeSide
}

func mediaSpec(id string) domain.Spec {
	return domain.Spec{WorkloadID: id, AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
}

func withCheckpoints(spec domain.Spec) context.Context {
	initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}
	return workloadcheckpoint.WithManager(context.Background(), initial, func(domain.Checkpoint) error { return nil })
}

func topologyUpdate(workloadID string) wcp.MediaControl {
	return wcp.MediaControl{Type: mediacontracts.TopologyUpdateType,
		Payload: json.RawMessage(`{"type":"` + mediacontracts.TopologyUpdateType + `","workload_id":"` + workloadID + `"}`)}
}

func TestMediaPlaneRefusesWhileNotReady(t *testing.T) {
	mp := NewMediaPlane()
	if err := mp.Validate(mediaSpec("wl")); !errors.Is(err, ErrMediaPlaneNotReady) {
		t.Fatalf("Validate = %v", err)
	}
	if mp.Capacity() != nil {
		t.Fatal("a plane that is not ready reports media capacity")
	}
	if err := mp.Deliver(topologyUpdate("wl")); !errors.Is(err, ErrMediaPlaneNotReady) {
		t.Fatalf("Deliver = %v", err)
	}
	started := make(chan string, 1)
	session, _ := startPlane(t, mp, planeHandler{name: "1", started: started}, newFakeFleet())
	mp.Attach(session)
	if err := mp.Validate(mediaSpec("wl")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the plane's capacity", func() bool { return mp.Capacity() != nil })
	mp.Detach(session)
	if mp.Capacity() != nil {
		t.Fatal("a detached plane's capacity is still reported")
	}
}

func TestMediaPlaneRelaysThePlanesMessages(t *testing.T) {
	mp := NewMediaPlane()
	fleet := newFakeFleet()
	session, _ := startPlane(t, mp, planeHandler{name: "1", started: make(chan string, 1)}, fleet)
	mp.Attach(session)
	fleet.out <- wcp.MediaControl{Type: mediacontracts.CertRequestType, Payload: json.RawMessage(`{}`)}
	select {
	case message := <-mp.Outbound():
		if message.Type != mediacontracts.CertRequestType {
			t.Fatalf("relayed %+v", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the plane's message did not reach the WCP client")
	}
	if err := mp.Deliver(topologyUpdate("wl")); err != nil {
		t.Fatal(err)
	}
	if got := <-fleet.delivered; got.Type != mediacontracts.TopologyUpdateType {
		t.Fatalf("the plane got %+v", got)
	}
}

func TestMediaPlaneResumesAWorkloadInTheNextPlaneProcess(t *testing.T) {
	mp := NewMediaPlane()
	started := make(chan string, 2)
	firstFleet := newFakeFleet()
	first, firstPlane := startPlane(t, mp, planeHandler{name: "1", block: true, started: started}, firstFleet)
	mp.Attach(first)
	if err := mp.Deliver(topologyUpdate("wl_media")); err != nil {
		t.Fatal(err)
	}
	<-firstFleet.delivered
	spec := mediaSpec("wl_media")
	type outcome struct {
		result domain.Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := mp.Execute(withCheckpoints(spec), spec)
		done <- outcome{result, err}
	}()
	if name := <-started; name != "1" {
		t.Fatalf("started in plane %s", name)
	}

	_ = firstPlane.Close()
	<-first.Done()
	mp.Detach(first)
	first.Conclude("")
	select {
	case got := <-done:
		t.Fatalf("the workload ended with its plane: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	secondFleet := newFakeFleet()
	second, _ := startPlane(t, mp, planeHandler{name: "2", started: started}, secondFleet)
	mp.Attach(second)
	select {
	case replayed := <-secondFleet.delivered:
		if !strings.Contains(string(replayed.Payload), "wl_media") {
			t.Fatalf("replayed %s", replayed.Payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the topology was not replayed to the new plane")
	}
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.result.Outputs["plane"] != "2" || got.result.Outputs["resumed"] != "true" {
		t.Fatalf("result = %+v, want plane 2, resumed", got.result)
	}
}

type viewFleet struct {
	*fakeFleet
	views chan *mediacontracts.Topology
	once  sync.Once
}

func newViewFleet() *viewFleet {
	return &viewFleet{fakeFleet: newFakeFleet(), views: make(chan *mediacontracts.Topology, 1)}
}

func (f *viewFleet) Deliver(message wcp.MediaControl) error {
	f.delivered <- message
	if message.Type != mediacontracts.TopologyUpdateType {
		return nil
	}
	_, topology, err := contracts.DecodeMediaTopologyUpdate(message.Payload)
	if err != nil {
		return err
	}
	f.views <- topology
	return nil
}

func (f *viewFleet) watch(string, uint64, uint64) (<-chan *mediacontracts.Topology, func()) {
	return f.views, func() { f.once.Do(func() { close(f.views) }) }
}

type endedHandler struct {
	runtime.Handler
	ended chan error
}

func (h endedHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	result, err := h.Handler.Execute(ctx, spec)
	h.ended <- err
	return result, err
}

func TestMediaWorkloadResumesOnItsSavedViewInTheNextNode(t *testing.T) {
	transcode := roommediatest.NewTranscode(t)
	spec := transcode.Spec
	stateDir := t.TempDir()
	handler := func(fleet *viewFleet) endedHandler {
		media := roommedia.NewHandler(roommedia.Config{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}",
			StateDir: stateDir, WatchTopology: fleet.watch})
		t.Cleanup(func() { _ = media.Close() })
		return endedHandler{Handler: media, ended: make(chan error, 1)}
	}

	firstNode := NewMediaPlane()
	firstFleet := newViewFleet()
	firstHandler := handler(firstFleet)
	first, firstPlane := startPlane(t, firstNode, firstHandler, firstFleet)
	firstNode.Attach(first)
	ctx, cancel := context.WithCancel(withCheckpoints(spec))
	defer cancel()
	go func() { _, _ = firstNode.Execute(ctx, spec) }()
	update := wcp.MediaControl{Type: mediacontracts.TopologyUpdateType, Payload: transcode.UpdateMessage(t, roommediatest.OfferRevision+1)}
	if err := firstNode.Deliver(update); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the node pulls its parent and starts its encoder", func() bool {
		return transcode.Pulls() >= 1 && transcode.Encoders() >= 1
	})

	_ = firstPlane.Close()
	<-first.Done()
	select {
	case err := <-firstHandler.ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the first plane's media node ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the first plane's media node did not end")
	}
	cancel()
	pulls, encoders := transcode.Pulls(), transcode.Encoders()

	nextNode := NewMediaPlane()
	nextFleet := newViewFleet()
	nextHandler := handler(nextFleet)
	next, _ := startPlane(t, nextNode, nextHandler, nextFleet)
	nextNode.Attach(next)
	resumed, stop := context.WithCancel(delivery.WithResumed(withCheckpoints(spec)))
	defer stop()
	go func() { _, _ = nextNode.Execute(resumed, spec) }()
	eventually(t, "the resumed node pulls its parent and starts its encoder", func() bool {
		return transcode.Pulls() > pulls && transcode.Encoders() > encoders
	})
	select {
	case replayed := <-nextFleet.delivered:
		t.Fatalf("the next node replayed %s", replayed.Payload)
	default:
	}

	stop()
	select {
	case <-nextHandler.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the resumed media node did not end")
	}
}

func TestMediaPlaneFailsWaitingWorkloadsWhenQuarantined(t *testing.T) {
	mp := NewMediaPlane()
	spec := mediaSpec("wl_waiting")
	done := make(chan error, 1)
	go func() {
		_, err := mp.Execute(withCheckpoints(spec), spec)
		done <- err
	}()

	mp.PlaneChanged(planes.Change{Plane: "media", From: planes.StateReady, To: planes.StateDisabled, Reason: planes.ReasonSupervisorStopped})
	select {
	case err := <-done:
		t.Fatalf("the node's stop failed a workload: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	mp.PlaneChanged(planes.Change{Plane: "media", From: planes.StateCrashed, To: planes.StateQuarantined, Reason: "3 crashes"})
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "quarantined") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a workload kept waiting for a quarantined plane")
	}

	mp.PlaneChanged(planes.Change{Plane: "media", From: planes.StateQuarantined, To: planes.StateStarting})
	ctx, cancel := context.WithTimeout(withCheckpoints(spec), 50*time.Millisecond)
	defer cancel()
	if _, err := mp.Execute(ctx, spec); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a released plane's workload: %v", err)
	}
}
