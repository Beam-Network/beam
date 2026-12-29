package planeapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type testMedia struct {
	out       chan wcp.MediaControl
	delivered chan wcp.MediaControl
	mu        sync.Mutex
	refuse    error
}

func newTestMedia() *testMedia {
	return &testMedia{out: make(chan wcp.MediaControl, 16), delivered: make(chan wcp.MediaControl, 16)}
}

func (m *testMedia) Capacity() *mediacontracts.WorkerCapacity {
	return &mediacontracts.WorkerCapacity{WorkerID: "wk_test"}
}
func (m *testMedia) Outbound() <-chan wcp.MediaControl { return m.out }
func (m *testMedia) Deliver(message wcp.MediaControl) error {
	m.mu.Lock()
	refuse := m.refuse
	m.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	m.delivered <- message
	return nil
}

func control(kind string) wcp.MediaControl {
	return wcp.MediaControl{Type: kind, Payload: json.RawMessage(`{"type":"` + kind + `"}`)}
}

type testHandler struct {
	media   *testMedia
	resumed chan bool
}

func (testHandler) Kind() domain.Kind { return domain.KindRoomMedia }
func (testHandler) Validate(spec domain.Spec) error {
	if spec.WorkloadID == "bad" {
		return errors.New("bad spec")
	}
	return nil
}
func (h testHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	if h.resumed != nil {
		h.resumed <- delivery.Resumed(ctx)
	}
	if spec.WorkloadID == "block" {
		<-ctx.Done()
		return domain.Result{Outputs: map[string]string{"stopped": "true"}}, ctx.Err()
	}
	workloadprogress.Report(ctx, map[string]string{"phase": "plane"})
	if err := workloadcheckpoint.Save(ctx, "beam.test.plane/1", nil, map[string]int{"pid": os.Getpid()}); err != nil {
		return domain.Result{}, err
	}

	h.media.out <- control(mediacontracts.SessionEventType)
	return domain.Result{Outputs: map[string]string{"ran": spec.WorkloadID}}, nil
}

type pair struct {
	session   *Session
	plane     *Conn
	served    chan error
	stopPlane context.CancelFunc
	media     *testMedia
	got       *received
}

type received struct {
	mu       sync.Mutex
	media    []wcp.MediaControl
	capacity *mediacontracts.WorkerCapacity
}

func (r *received) messages() []wcp.MediaControl {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wcp.MediaControl(nil), r.media...)
}

func connect(t *testing.T, handler func(*testMedia) testHandler) *pair {
	t.Helper()
	listener, err := Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	media := newTestMedia()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p := &pair{served: make(chan error, 1), stopPlane: cancel, media: media, got: &received{}}
	dialed := make(chan *Conn, 1)
	go func() {
		conn, err := Dial(listener.Path(), Hello{Plane: "media", Secret: listener.Secret(), PID: os.Getpid()})
		if err != nil {
			t.Error(err)
			close(dialed)
			return
		}
		dialed <- conn
		p.served <- Serve(ctx, conn, Plane{Handler: handler(media), Media: media, CapacityInterval: 20 * time.Millisecond})
	}()
	acceptContext, cancelAccept := context.WithTimeout(ctx, 5*time.Second)
	defer cancelAccept()
	conn, hello, err := listener.Accept(acceptContext)
	if err != nil {
		t.Fatal(err)
	}
	if hello.Plane != "media" || hello.PID != os.Getpid() {
		t.Fatalf("hello = %+v", hello)
	}
	p.plane = <-dialed
	p.session = NewSession(conn, "media", SessionHooks{
		Media: func(_ *Session, message wcp.MediaControl) {
			p.got.mu.Lock()
			p.got.media = append(p.got.media, message)
			p.got.mu.Unlock()
		},
		Capacity: func(_ *Session, capacity *mediacontracts.WorkerCapacity) {
			p.got.mu.Lock()
			p.got.capacity = capacity
			p.got.mu.Unlock()
		},
	})
	go p.session.Run()
	t.Cleanup(func() { _ = p.session.Close() })
	select {
	case <-p.session.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("the plane never said ready")
	}
	if err := p.session.Grant(64); err != nil {
		t.Fatal(err)
	}
	return p
}

func plainHandler(media *testMedia) testHandler { return testHandler{media: media} }

func engineContext(spec domain.Spec, saved *[]domain.Checkpoint, progress *[]map[string]string) context.Context {
	ctx := workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) { *progress = append(*progress, outputs) })
	initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}
	return workloadcheckpoint.WithManager(ctx, initial, func(value domain.Checkpoint) error {
		*saved = append(*saved, value)
		return nil
	})
}

func TestListenerIsPrivateAndRefusesAWrongSecret(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "planes")
	listener, err := Listen(dir, "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the socket directory is not owner-only: %v %v", info.Mode(), err)
	}
	if info, err := os.Stat(listener.Path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the socket is not owner-only: %v %v", info.Mode(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	accepted := make(chan Hello, 1)
	go func() {
		conn, hello, err := listener.Accept(ctx)
		if err == nil {
			_ = conn.Close()
			accepted <- hello
		}
		close(accepted)
	}()
	impostor, err := Dial(listener.Path(), Hello{Plane: "media", Secret: "guessed", PID: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer impostor.Close()
	if _, err := impostor.Receive(); err == nil {
		t.Fatal("a connection with a wrong secret stayed open")
	}
	other, err := Dial(listener.Path(), Hello{Plane: "rooms", Secret: listener.Secret(), PID: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Receive(); err == nil {
		t.Fatal("another plane's connection stayed open")
	}
	good, err := Dial(listener.Path(), Hello{Plane: "media", Secret: listener.Secret(), PID: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	if hello := <-accepted; hello.PID != 3 {
		t.Fatalf("accepted %+v, want the plane with the secret", hello)
	}
	_ = listener.Close()
	if _, err := os.Stat(listener.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket stays after Close: %v", err)
	}
}

func TestListenerShortensALongSocketPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a-state-directory-whose-path-is-far-too-long-for-a-unix-socket-path-limit", "planes")
	listener, err := Listen(dir, "media")
	if err != nil {
		t.Fatal(err)
	}
	if len(listener.Path()) > maxSocketPath {
		t.Fatalf("socket path %q is too long", listener.Path())
	}
	temporary := filepath.Dir(listener.Path())
	_ = listener.Close()
	if _, err := os.Stat(temporary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the temporary socket directory stays: %v", err)
	}
}

func TestExecuteRoundTripCarriesProgressCheckpointMediaAndResult(t *testing.T) {
	p := connect(t, plainHandler)
	spec := domain.Spec{WorkloadID: "wl_1", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	var saved []domain.Checkpoint
	var progress []map[string]string
	result, err := p.session.Execute(engineContext(spec, &saved, &progress), spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outputs["ran"] != "wl_1" {
		t.Fatalf("result = %+v", result)
	}
	if len(progress) != 1 || progress[0]["phase"] != "plane" {
		t.Fatalf("progress = %v", progress)
	}
	if len(saved) != 1 || saved[0].Schema != "beam.test.plane/1" || saved[0].Sequence != 1 || saved[0].WorkloadID != "wl_1" {
		t.Fatalf("checkpoints = %+v", saved)
	}

	messages := p.got.messages()
	if len(messages) != 1 || messages[0].Type != mediacontracts.SessionEventType {
		t.Fatalf("media before the result = %+v", messages)
	}
}

func TestExecuteResumedAndFromTheLastCheckpoint(t *testing.T) {
	resumed := make(chan bool, 1)
	p := connect(t, func(media *testMedia) testHandler { return testHandler{media: media, resumed: resumed} })
	spec := domain.Spec{WorkloadID: "wl_2", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	var saved []domain.Checkpoint
	var progress []map[string]string
	ctx := engineContext(spec, &saved, &progress)
	if err := workloadcheckpoint.Save(ctx, "beam.test.plane/1", nil, map[string]int{"before": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.session.Execute(delivery.WithResumed(ctx), spec); err != nil {
		t.Fatal(err)
	}
	if !<-resumed {
		t.Fatal("the plane did not run the workload as resumed")
	}
	if len(saved) != 2 || saved[1].Sequence != 2 {
		t.Fatalf("the plane did not continue from the node's checkpoint: %+v", saved)
	}
}

func TestValidateMediaAndCapacity(t *testing.T) {
	p := connect(t, plainHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.session.Validate(ctx, domain.Spec{WorkloadID: "bad", Kind: domain.KindRoomMedia}); err == nil || err.Error() != "bad spec" {
		t.Fatalf("Validate(bad) = %v", err)
	}
	if err := p.session.Validate(ctx, domain.Spec{WorkloadID: "good", Kind: domain.KindRoomMedia}); err != nil {
		t.Fatal(err)
	}
	update := control(mediacontracts.TopologyUpdateType)
	if err := p.session.DeliverMedia(ctx, update); err != nil {
		t.Fatal(err)
	}
	if got := <-p.media.delivered; got.Type != update.Type {
		t.Fatalf("the plane got %+v", got)
	}
	p.media.mu.Lock()
	p.media.refuse = errors.New("refused by the fleet")
	p.media.mu.Unlock()
	if err := p.session.DeliverMedia(ctx, update); err == nil || err.Error() != "refused by the fleet" {
		t.Fatalf("a refusal did not come back: %v", err)
	}
	p.got.mu.Lock()
	capacity := p.got.capacity
	p.got.mu.Unlock()
	if capacity == nil || capacity.WorkerID != "wk_test" {
		t.Fatalf("capacity = %+v", capacity)
	}
}

func TestCancelEndsTheExecutionInThePlane(t *testing.T) {
	p := connect(t, plainHandler)
	spec := domain.Spec{WorkloadID: "block", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	var saved []domain.Checkpoint
	var progress []map[string]string
	ctx, cancel := context.WithCancel(engineContext(spec, &saved, &progress))
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	result, err := p.session.Execute(ctx, spec)

	if err == nil || err.Error() != context.Canceled.Error() {
		t.Fatalf("err = %v", err)
	}
	if result.Outputs["stopped"] != "true" {
		t.Fatalf("the plane's terminal result was not returned: %+v", result)
	}
}

func TestPlaneGoneEndsItsExecutions(t *testing.T) {
	p := connect(t, plainHandler)
	spec := domain.Spec{WorkloadID: "block", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	var saved []domain.Checkpoint
	var progress []map[string]string
	done := make(chan error, 1)
	go func() {
		_, err := p.session.Execute(engineContext(spec, &saved, &progress), spec)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	_ = p.plane.Close()
	p.session.Conclude("")
	select {
	case err := <-done:
		if !errors.Is(err, ErrPlaneGone) {
			t.Fatalf("err = %v, want ErrPlaneGone", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the execution outlived its plane")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.session.Validate(ctx, spec); !errors.Is(err, ErrPlaneGone) {
		t.Fatalf("a request to a gone plane: %v", err)
	}

	if err := <-p.served; err == nil {
		t.Fatal("Serve returned nil after its connection broke")
	}
}

func TestDrainStopsAnIdlePlane(t *testing.T) {
	p := connect(t, plainHandler)
	if err := p.session.Drain(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.served:
		if err != nil {
			t.Fatalf("a drained plane returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drained plane did not stop")
	}
}

func TestFailedPlaneReportsWhy(t *testing.T) {
	listener, err := Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := Dial(listener.Path(), Hello{Plane: "media", Secret: listener.Secret()})
		if err != nil {
			return
		}
		_ = conn.Send(Frame{Type: FrameFailed, Error: "listen tcp :443: address already in use"})
		_ = conn.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := NewSession(conn, "media", SessionHooks{})
	session.Run()
	err = session.Err()
	if !errors.Is(err, ErrPlaneGone) || err.Error() != "media plane failed: listen tcp :443: address already in use" {
		t.Fatalf("Err() = %v", err)
	}
}
