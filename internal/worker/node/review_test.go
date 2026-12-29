package node

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func hungPlane(t *testing.T, mp *MediaPlane) *planeapi.Session {
	t.Helper()
	listener, err := planeapi.Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: "media", Secret: listener.Secret()})
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.Send(planeapi.Frame{Type: planeapi.FrameReady})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := planeapi.NewSession(conn, "media", mp.Hooks())
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	<-session.Ready()
	return session
}

func TestDeliverNeverBlocksOnAHungPlane(t *testing.T) {
	mp := NewMediaPlane()
	mp.Attach(hungPlane(t, mp))
	payload, _ := json.Marshal(map[string]string{"type": mediacontracts.CertResultType, "fill": strings.Repeat("x", 64<<10)})
	started := time.Now()
	for index := 0; index < 200; index++ {
		_ = mp.Deliver(wcp.MediaControl{Type: mediacontracts.CertResultType, Payload: payload})
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("200 deliveries to a hung plane took %s in the WCP read loop", elapsed)
	}

	started = time.Now()
	_ = mp.Validate(mediaSpec("wl"))
	if elapsed := time.Since(started); elapsed > validateTimeout+time.Second {
		t.Fatalf("validating in a hung plane took %s", elapsed)
	}
}

func TestHooksNeverBlockAndIgnoreAStalePlane(t *testing.T) {
	mp := NewMediaPlane()
	hooks := mp.Hooks()
	done := make(chan struct{})
	go func() {
		for index := 0; index < 2*outboundQueue; index++ {
			hooks.Media(nil, wcp.MediaControl{Type: mediacontracts.SessionEventType, Payload: json.RawMessage(`{}`)})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the media hook blocked with nobody reading")
	}

	started := make(chan string, 2)
	old, oldPlane := startPlane(t, mp, planeHandler{name: "1", started: started}, newFakeFleet())
	mp.Attach(old)
	_ = oldPlane.Close()
	<-old.Done()
	mp.Detach(old)
	current, _ := startPlane(t, mp, planeHandler{name: "2", started: started}, newFakeFleet())
	mp.Attach(current)
	stale := &mediacontracts.WorkerCapacity{WorkerID: "stale"}
	hooks.Capacity(old, stale)
	if got := mp.Capacity(); got != nil && got.WorkerID == "stale" {
		t.Fatal("a stale plane's capacity is reported")
	}
}

type crashingHandler struct{ crash chan struct{} }

func (crashingHandler) Kind() domain.Kind          { return domain.KindRoomMedia }
func (crashingHandler) Validate(domain.Spec) error { return nil }
func (h crashingHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	h.crash <- struct{}{}
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestAWorkloadThatCrashesThePlaneFailsAlone(t *testing.T) {
	mp := NewMediaPlane()
	spec := mediaSpec("wl_poison")
	done := make(chan error, 1)
	go func() {
		_, err := mp.Execute(withCheckpoints(spec), spec)
		done <- err
	}()
	planesStarted := 0
	for {
		crash := make(chan struct{}, 1)
		listener, err := planeapi.Listen(t.TempDir(), "media")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		planeSide := make(chan *planeapi.Conn, 1)
		go func() {
			conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: "media", Secret: listener.Secret()})
			if err != nil {
				close(planeSide)
				return
			}
			planeSide <- conn
			_ = planeapi.Serve(ctx, conn, planeapi.Plane{Handler: crashingHandler{crash: crash}})
		}()
		conn, _, err := listener.Accept(ctx)
		_ = listener.Close()
		if err != nil {
			t.Fatal(err)
		}
		session := planeapi.NewSession(conn, "media", mp.Hooks())
		go session.Run()
		<-session.Ready()
		mp.Attach(session)
		planesStarted++
		select {
		case <-crash:
		case err := <-done:
			t.Fatalf("the workload ended before it ran in plane %d: %v", planesStarted, err)
		case <-time.After(5 * time.Second):
			t.Fatal("the workload did not run")
		}
		_ = (<-planeSide).Close()
		<-session.Done()
		mp.Detach(session)
		session.Conclude("")
		cancel()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "went away 2 times") {
				t.Fatalf("err = %v", err)
			}
			if planesStarted != 2 {
				t.Fatalf("the workload failed after %d plane losses, want %d", planesStarted, maxPlaneLosses)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
		if planesStarted > maxPlaneLosses {
			t.Fatal("the workload kept resuming")
		}
	}
}

func TestASilentPlaneIsRestarted(t *testing.T) {
	dir := t.TempDir()
	process := &Process{Name: "media", Executable: os.Args[0], Arguments: []string{"-test.run=^TestHelperPlaneProcess$"},
		Environment:  append(os.Environ(), "BEAM_TEST_PLANE_HELPER=1", "BEAM_TEST_PLANE_DIR="+dir, "BEAM_TEST_PLANE_SILENT=1"),
		SocketDir:    filepath.Join(t.TempDir(), "planes"),
		Config:       func() (any, error) { return map[string]string{"setting": "value"}, nil },
		ReadyTimeout: 30 * time.Second, SilenceTimeout: 600 * time.Millisecond, Stdout: io.Discard, Stderr: io.Discard}
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor()},
		planes.Plane{Descriptor: mediaDescriptor(), Run: process.Run})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	_ = nodePlanes.Enable("media")
	eventually(t, "the silent plane is restarted", func() bool {
		status, _ := nodePlanes.Status("media")
		return status.Restarts >= 1 && strings.Contains(status.LastError, "silent")
	})
	first := planePIDs(t, dir)[0]
	eventually(t, "the silent plane's process is gone", func() bool { return syscall.Kill(first, 0) != nil })
}

func readPIDs(t *testing.T, dir, prefix string) []int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		if value, ok := strings.CutPrefix(entry.Name(), prefix); ok {
			pid, _ := strconv.Atoi(value)
			pids = append(pids, pid)
		}
	}
	return pids
}
