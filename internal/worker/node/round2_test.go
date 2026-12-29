package node

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func creditPlane(t *testing.T, mp *MediaPlane) (*planeapi.Session, chan int) {
	t.Helper()
	listener, err := planeapi.Listen(t.TempDir(), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	credits := make(chan int, 64)
	go func() {
		conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: "media", Secret: listener.Secret()})
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.Send(planeapi.Frame{Type: planeapi.FrameReady})
		for {
			frame, err := conn.Receive()
			if err != nil {
				return
			}
			if frame.Type == planeapi.FrameCredit {
				credits <- frame.Credit
			}
		}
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
	return session, credits
}

func sumCredits(t *testing.T, credits chan int, want int) {
	t.Helper()
	total := 0
	deadline := time.After(5 * time.Second)
	for total < want {
		select {
		case credit := <-credits:
			total += credit
		case <-deadline:
			t.Fatalf("credits %d, want %d", total, want)
		}
	}
	if total != want {
		t.Fatalf("credits %d, want %d", total, want)
	}
}

func TestCreditsFollowTheQueuesRoom(t *testing.T) {
	mp := NewMediaPlane()
	session, credits := creditPlane(t, mp)
	mp.Attach(session)
	sumCredits(t, credits, outboundQueue)
	hooks := mp.Hooks()
	for index := 0; index < 100; index++ {
		hooks.Media(session, wcp.MediaControl{Type: mediacontracts.SessionEventType})
	}
	for index := 0; index < 100; index++ {
		<-mp.Outbound()
	}
	sumCredits(t, credits, 100)

	_ = session.Close()
	<-session.Done()
	mp.mu.Lock()
	before := m(mp)
	mp.mu.Unlock()
	for index := 0; index < creditBatch; index++ {
		hooks.Media(session, wcp.MediaControl{Type: mediacontracts.SessionEventType})
		<-mp.Outbound()
	}
	time.Sleep(3 * creditInterval)
	mp.mu.Lock()
	after := m(mp)
	mp.mu.Unlock()
	if after.granted-after.received > before.granted-before.received {
		t.Fatalf("credits refused by a gone plane were kept: %+v -> %+v", before, after)
	}
}

type creditState struct{ granted, received int }

func m(mp *MediaPlane) creditState { return creditState{mp.granted, mp.received} }

func TestOnlyTheWorkloadNamedInTheCrashIsCounted(t *testing.T) {
	dir := t.TempDir()
	mp := NewMediaPlane()
	var nodePlanes *Planes
	process := &Process{Name: "media", Executable: os.Args[0], Arguments: []string{"-test.run=^TestHelperPlaneProcess$"},
		Environment: append(os.Environ(), "BEAM_TEST_PLANE_HELPER=1", "BEAM_TEST_PLANE_DIR="+dir),
		SocketDir:   filepath.Join(t.TempDir(), "planes"),
		Config:      func() (any, error) { return map[string]string{"setting": "value"}, nil },
		Hooks:       mp.Hooks(), Attach: mp.Attach, Detach: mp.Detach,
		Withdraw: func() { nodePlanes.Withdraw("media") }, Restore: func() { nodePlanes.Restore("media") },
		ReadyTimeout: 30 * time.Second, Stdout: io.Discard, Stderr: io.Discard}
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor()},
		planes.Plane{Descriptor: mediaDescriptor(), Run: process.Run})
	if err != nil {
		t.Fatal(err)
	}
	nodePlanes.OnChange(mp.PlaneChanged)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	_ = nodePlanes.Enable("media")
	if err := nodePlanes.WaitReady(ctx, "media", 0); err != nil {
		t.Fatal(err)
	}
	innocentSpec, crashSpec := mediaSpec("wl_innocent"), mediaSpec("wl_crash")
	innocentContext, stopInnocent := context.WithCancel(withCheckpoints(innocentSpec))
	defer stopInnocent()
	innocent := make(chan error, 1)
	go func() {
		_, err := mp.Execute(innocentContext, innocentSpec)
		innocent <- err
	}()
	eventually(t, "the innocent workload runs", func() bool { return len(readPIDs(t, dir, "ran-")) >= 1 })
	crashed := make(chan error, 1)
	go func() {
		_, err := mp.Execute(withCheckpoints(crashSpec), crashSpec)
		crashed <- err
	}()
	select {
	case err := <-crashed:
		if err == nil || !strings.Contains(err.Error(), "because of this workload") {
			t.Fatalf("the crashing workload = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the crashing workload kept resuming")
	}

	eventually(t, "the plane restarted after each loss", func() bool {
		status, _ := nodePlanes.Status("media")
		return status.Restarts == maxPlaneLosses && status.State == planes.StateReady
	})
	select {
	case err := <-innocent:
		t.Fatalf("the innocent workload was failed: %v", err)
	default:
	}
	eventually(t, "the innocent workload runs resumed in the last plane", func() bool {
		return len(readPIDs(t, dir, "pid-")) == maxPlaneLosses+1 && exists(filepath.Join(dir, "ran-"+strconv.Itoa(newest(t, dir))+"-resumed"))
	})
	stopInnocent()
	<-innocent
}

func TestPlaneEnvironmentKeepsProxiesAndContainerSettings(t *testing.T) {
	for name, value := range map[string]string{"HTTPS_PROXY": "http://proxy:3128", "no_proxy": "localhost",
		"DOCKER_CONTEXT": "rootless", "CONTAINERS_CONF": "/etc/containers/containers.conf", "XDG_CONFIG_HOME": "/home/w/.config"} {
		t.Setenv(name, value)
		if !slices.Contains(PlaneEnvironment(), name+"="+value) {
			t.Fatalf("the plane misses %s", name)
		}
	}
	environment := withTracebackLabels([]string{"PATH=/bin", "GODEBUG=madvdontneed=1"})
	if !slices.Contains(environment, "GODEBUG=madvdontneed=1,tracebacklabels=1") {
		t.Fatalf("GODEBUG = %v", environment)
	}
}

func newest(t *testing.T, dir string) int {
	t.Helper()
	latest, pid := time.Time{}, 0
	for _, candidate := range readPIDs(t, dir, "pid-") {
		info, err := os.Stat(filepath.Join(dir, "pid-"+strconv.Itoa(candidate)))
		if err == nil && info.ModTime().After(latest) {
			latest, pid = info.ModTime(), candidate
		}
	}
	return pid
}
