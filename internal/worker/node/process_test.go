package node

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type helperHandler struct{ dir string }

func (helperHandler) Kind() domain.Kind          { return domain.KindRoomMedia }
func (helperHandler) Validate(domain.Spec) error { return nil }
func (h helperHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	if spec.WorkloadID == "wl_crash" {

		go func() {
			time.Sleep(300 * time.Millisecond)
			panic("a media node hit bad input")
		}()
	}
	name := "ran-" + strconv.Itoa(os.Getpid())
	if delivery.Resumed(ctx) {
		name += "-resumed"
	}
	_ = os.WriteFile(filepath.Join(h.dir, name), nil, 0o600)
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestHelperPlaneProcess(t *testing.T) {
	if os.Getenv("BEAM_TEST_PLANE_HELPER") != "1" {
		return
	}
	dir := os.Getenv("BEAM_TEST_PLANE_DIR")
	conn, err := planeapi.DialFromEnvironment("media", "test")
	if err != nil {
		os.Exit(3)
	}
	frame, err := conn.Receive()
	if err != nil || frame.Type != planeapi.FrameConfigure || string(frame.Config) != `{"setting":"value"}` {
		_ = conn.Send(planeapi.Frame{Type: planeapi.FrameFailed, Error: "unexpected configuration"})
		os.Exit(4)
	}
	if os.Getenv(planeapi.SecretEnvironment) != "" {
		os.Exit(5)
	}
	if os.Getenv("BEAM_TEST_PLANE_CHILD") == "1" {

		child := exec.Command("sleep", "60")
		if child.Start() == nil {
			_ = os.WriteFile(filepath.Join(dir, "child-"+strconv.Itoa(child.Process.Pid)), nil, 0o600)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "pid-"+strconv.Itoa(os.Getpid())), nil, 0o600)
	if os.Getenv("BEAM_TEST_PLANE_SILENT") == "1" {
		_ = conn.Send(planeapi.Frame{Type: planeapi.FrameReady})
		time.Sleep(time.Hour)
	}
	_ = planeapi.Serve(context.Background(), conn, planeapi.Plane{Handler: helperHandler{dir: dir}})
	os.Exit(0)
}

func planePIDs(t *testing.T, dir string) []int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		if value, ok := strings.CutPrefix(entry.Name(), "pid-"); ok {
			pid, _ := strconv.Atoi(value)
			pids = append(pids, pid)
		}
	}
	return pids
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestProcessCrashIsRestarted(t *testing.T) {
	dir := t.TempDir()
	mp := NewMediaPlane()
	process := &Process{Name: "media", Executable: os.Args[0], Arguments: []string{"-test.run=^TestHelperPlaneProcess$"},
		Environment: append(os.Environ(), "BEAM_TEST_PLANE_HELPER=1", "BEAM_TEST_PLANE_DIR="+dir, "BEAM_TEST_PLANE_CHILD=1"),
		SocketDir:   filepath.Join(t.TempDir(), "planes"),
		Config:      func() (any, error) { return map[string]string{"setting": "value"}, nil },
		Hooks:       mp.Hooks(), Attach: mp.Attach, Detach: mp.Detach,
		ReadyTimeout: 30 * time.Second, Stdout: io.Discard, Stderr: io.Discard}
	other := newSwitchedPlane()
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor()},
		planes.Plane{Descriptor: mediaDescriptor(), Run: process.Run},
		planes.Plane{Descriptor: planes.Descriptor{Name: "tunnels", Capabilities: []string{"tunnel.http"}}, Run: other.run})
	if err != nil {
		t.Fatal(err)
	}
	nodePlanes.OnChange(mp.PlaneChanged)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	if err := nodePlanes.Enable("media", "tunnels"); err != nil {
		t.Fatal(err)
	}
	if err := nodePlanes.WaitReady(ctx, "media", 0); err != nil {
		t.Fatal(err)
	}
	<-other.runs
	if got := nodePlanes.Capabilities(); !slices.Equal(got, workerCapabilities) {
		t.Fatalf("ready: %v", got)
	}
	pids := planePIDs(t, dir)
	if len(pids) != 1 {
		t.Fatalf("plane processes: %v", pids)
	}
	if entries, _ := os.ReadDir(process.SocketDir); len(entries) != 0 {
		t.Fatalf("the plane socket stays once the plane connected: %v", entries)
	}
	spec := mediaSpec("wl_running")
	workloadContext, stopWorkload := context.WithCancel(withCheckpoints(spec))
	defer stopWorkload()
	done := make(chan error, 1)
	go func() {
		_, err := mp.Execute(workloadContext, spec)
		done <- err
	}()
	eventually(t, "the workload runs in the plane", func() bool {
		return exists(filepath.Join(dir, "ran-"+strconv.Itoa(pids[0])))
	})

	children := readPIDs(t, dir, "child-")
	if len(children) != 1 || syscall.Kill(children[0], 0) != nil {
		t.Fatalf("the plane's child is not running: %v", children)
	}
	if err := syscall.Kill(pids[0], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the killed plane's child is gone", func() bool { return syscall.Kill(children[0], 0) != nil })
	eventually(t, "a new plane process", func() bool { return len(planePIDs(t, dir)) == 2 })
	eventually(t, "the media plane is ready again", func() bool {
		status, _ := nodePlanes.Status("media")
		return status.State == planes.StateReady && status.Restarts == 1
	})
	if got := nodePlanes.Capabilities(); !slices.Equal(got, workerCapabilities) {
		t.Fatalf("after the restart: %v", got)
	}
	second := planePIDs(t, dir)
	second = slices.DeleteFunc(second, func(pid int) bool { return pid == pids[0] })
	eventually(t, "the workload resumes in the new plane", func() bool {
		return exists(filepath.Join(dir, "ran-"+strconv.Itoa(second[0])+"-resumed"))
	})
	select {
	case err := <-done:
		t.Fatalf("the workload ended with the crash: %v", err)
	default:
	}
	if status, _ := nodePlanes.Status("tunnels"); status.State != planes.StateReady || status.Restarts != 0 {
		t.Fatalf("the other plane was touched: %+v", status)
	}
	stopWorkload()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled workload did not end")
	}
	nodePlanes.Stop()
	if syscall.Kill(second[0], 0) == nil {
		eventually(t, "the plane process stops with the node", func() bool { return syscall.Kill(second[0], 0) != nil })
	}
}

func TestPlaneEnvironmentIsAnAllowList(t *testing.T) {
	t.Setenv("BEAM_WORKER_CONTROL_TOKEN", "control-secret")
	t.Setenv("SOME_OPERATOR_SECRET", "other-secret")
	t.Setenv("BEAM_MEDIA_EDGE_DOMAIN", "example.test")
	t.Setenv("LC_ALL", "C")
	environment := PlaneEnvironment(MediaEnvironmentPrefix)
	for _, withheld := range []string{"BEAM_WORKER_CONTROL_TOKEN=control-secret", "SOME_OPERATOR_SECRET=other-secret"} {
		if slices.Contains(environment, withheld) {
			t.Fatalf("the plane inherits %s", withheld)
		}
	}
	if !slices.Contains(environment, "LC_ALL=C") || !slices.Contains(environment, "PATH="+os.Getenv("PATH")) {
		t.Fatal("the plane misses the locale or PATH")
	}
	if !slices.Contains(environment, "BEAM_MEDIA_EDGE_DOMAIN=example.test") {
		t.Fatal("the plane misses the media environment its handlers read")
	}
}
