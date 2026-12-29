package planeapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func rawPlane(t *testing.T) (*Session, *Conn) {
	t.Helper()
	listener, err := Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	planeSide := make(chan *Conn, 1)
	go func() {
		conn, err := Dial(listener.Path(), Hello{Plane: "media", Secret: listener.Secret()})
		if err == nil {
			_ = conn.Send(Frame{Type: FrameReady})
		}
		planeSide <- conn
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := NewSession(conn, "media", SessionHooks{})
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	plane := <-planeSide
	if plane == nil {
		t.Fatal("the plane did not connect")
	}
	t.Cleanup(func() { _ = plane.Close() })
	<-session.Ready()
	return session, plane
}

func TestAHungPlaneNeverBlocksTheNode(t *testing.T) {
	writeTimeout = 500 * time.Millisecond
	defer func() { writeTimeout = WriteTimeout }()
	session, _ := rawPlane(t)
	payload, _ := json.Marshal(map[string]string{"type": mediacontracts.TopologyUpdateType, "fill": strings.Repeat("x", 256<<10)})
	message := wcp.MediaControl{Type: mediacontracts.TopologyUpdateType, Payload: payload}
	var last error
	for attempt := 0; attempt < 64; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		started := time.Now()
		last = session.DeliverMedia(ctx, message)
		cancel()
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("a delivery to a hung plane took %s", elapsed)
		}
		if errors.Is(last, context.DeadlineExceeded) {
			break
		}
	}
	if !errors.Is(last, context.DeadlineExceeded) {
		t.Fatalf("the caller's deadline did not end its wait: %v", last)
	}

	select {
	case <-session.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session of a hung plane did not end after the write timeout")
	}
	if err := session.Grant(1); !errors.Is(err, ErrPlaneGone) {
		t.Fatalf("a credit to a gone plane: %v", err)
	}
}

func TestAnExpiredCallerDeadlineKeepsTheConnection(t *testing.T) {
	session, plane := rawPlane(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := session.Validate(ctx, domain.Spec{Kind: domain.KindRoomMedia}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired validate = %v", err)
	}
	if err := session.Grant(7); err != nil {
		t.Fatal(err)
	}
	frame, err := plane.Receive()
	if err != nil || frame.Type != FrameCredit || frame.Credit != 7 {
		t.Fatalf("the plane got %+v, %v; want the credit", frame, err)
	}
	select {
	case <-session.Done():
		t.Fatal("an expired caller deadline closed the connection")
	default:
	}
}

func TestTheReaderNeverWaitsForASlowExecution(t *testing.T) {
	session, plane := rawPlane(t)
	go func() {

		var executeID string
		for {
			frame, err := plane.Receive()
			if err != nil {
				return
			}
			switch frame.Type {
			case FrameExecute:
				executeID = frame.ID
				for index := 0; index < 500; index++ {
					_ = plane.Send(Frame{Type: FrameEvent, ID: executeID, Event: &Event{Type: EventProgress, Progress: map[string]string{"n": "x"}}})
				}
			case FrameValidate:
				_ = plane.Send(Frame{Type: FrameReply, ID: frame.ID})
				_ = plane.Send(Frame{Type: FrameEvent, ID: executeID, Event: &Event{Type: EventResult, Result: &domain.Result{Outputs: map[string]string{"done": "yes"}}}})
			}
		}
	}()
	release := make(chan struct{})
	ctx := workloadprogress.WithReporter(context.Background(), func(map[string]string) { <-release })
	spec := domain.Spec{WorkloadID: "wl_slow", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	done := make(chan error, 1)
	go func() {
		_, err := session.Execute(ctx, spec)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	validateContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := session.Validate(validateContext, spec); err != nil {
		t.Fatalf("a slow execution blocked the session's reader: %v", err)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the execution did not end")
	}
}

func TestClosingIsSignalledBeforeTheReaderEnds(t *testing.T) {
	session, _ := rawPlane(t)
	_ = session.Close()
	select {
	case <-session.Closing():
	default:
		t.Fatal("Closing is not closed after Close")
	}
}
