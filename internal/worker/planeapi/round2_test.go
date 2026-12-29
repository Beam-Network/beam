package planeapi

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type slowMedia struct {
	calls atomic.Int32
	out   chan wcp.MediaControl
}

func (m *slowMedia) Capacity() *mediacontracts.WorkerCapacity {
	if m.calls.Add(1) > 1 {
		time.Sleep(3 * time.Second)
	}
	return &mediacontracts.WorkerCapacity{WorkerID: "wk_slow"}
}
func (m *slowMedia) Outbound() <-chan wcp.MediaControl { return m.out }
func (m *slowMedia) Deliver(wcp.MediaControl) error    { return nil }

type panickingHandler struct{}

func (panickingHandler) Kind() domain.Kind          { return domain.KindRoomMedia }
func (panickingHandler) Validate(domain.Spec) error { return nil }
func (panickingHandler) Execute(_ context.Context, spec domain.Spec) (domain.Result, error) {
	if spec.WorkloadID == "wl_panic" {
		panic("bad input")
	}
	return domain.Result{Outputs: map[string]string{"ok": "true"}}, nil
}

func servePlane(t *testing.T, plane Plane) *Session {
	t.Helper()
	listener, err := Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		conn, err := Dial(listener.Path(), Hello{Plane: "media", Secret: listener.Secret()})
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = Serve(ctx, conn, plane)
	}()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := NewSession(conn, "media", SessionHooks{})
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	<-session.Ready()
	return session
}

func TestPingsDoNotWaitForASlowCapacityProbe(t *testing.T) {
	media := &slowMedia{out: make(chan wcp.MediaControl)}
	session := servePlane(t, Plane{Handler: plainHandler(newTestMedia()), Media: media,
		CapacityInterval: 100 * time.Millisecond, PingInterval: 50 * time.Millisecond})
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if quiet := time.Since(session.LastFrame()); quiet > 500*time.Millisecond {
			t.Fatalf("the plane was silent for %s while its capacity probe hung", quiet)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if media.calls.Load() < 2 {
		t.Fatal("the capacity was not measured again")
	}
}

func TestAPanicFailsItsExecutionAndThePlaneGoesOn(t *testing.T) {
	session := servePlane(t, Plane{Handler: panickingHandler{}, Logf: func(string, ...any) {}})
	spec := domain.Spec{WorkloadID: "wl_panic", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	var saved []domain.Checkpoint
	var progress []map[string]string
	_, err := session.Execute(engineContext(spec, &saved, &progress), spec)
	if err == nil || !strings.Contains(err.Error(), "panicked") || strings.Contains(err.Error(), ErrPlaneGone.Error()) {
		t.Fatalf("a panicking workload = %v, want its own failure", err)
	}
	other := domain.Spec{WorkloadID: "wl_fine", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	result, err := session.Execute(engineContext(other, &saved, &progress), other)
	if err != nil || result.Outputs["ok"] != "true" {
		t.Fatalf("the plane did not go on: %+v %v", result, err)
	}
}

func TestCrashedExecutionReadsTheTracebackLabel(t *testing.T) {
	cases := map[string]string{
		"2026/11/22 media roles …\npanic: index out of range [3] with length 2\n\ngoroutine 57 [running] {beam_execution: 12}:\nmain.f()\n": "12",
		"panic: boom [recovered]\n\tpanic: again\n\ngoroutine 9 [running] {\"other\": x, beam_execution: 4}:\n":                             "4",
		"fatal error: concurrent map writes\n\ngoroutine 3 [running] {beam_execution: 7}:\n":                                                "7",
		"panic: outside\n\ngoroutine 1 [running]:\nmain.main()\n":                                                                           "",
		"plane media: execution 3 panicked\npanic is just a word here\n":                                                                    "",
		"": "",
	}
	for output, want := range cases {
		if got := CrashedExecution([]byte(output)); got != want {
			t.Fatalf("CrashedExecution(%q) = %q, want %q", output, got, want)
		}
	}
}
