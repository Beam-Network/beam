package node

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type deadlockedFleet struct {
	calls atomic.Int32
	out   chan wcp.MediaControl
}

func (f *deadlockedFleet) Capacity() *mediacontracts.WorkerCapacity {
	if f.calls.Add(1) > 1 {
		select {}
	}
	return &mediacontracts.WorkerCapacity{WorkerID: "wk_deadlocked"}
}
func (f *deadlockedFleet) Outbound() <-chan wcp.MediaControl { return f.out }
func (f *deadlockedFleet) Deliver(wcp.MediaControl) error    { return nil }

func TestHelperStalledPlane(t *testing.T) {
	if os.Getenv("BEAM_TEST_STALLED_PLANE") != "1" {
		return
	}
	conn, err := planeapi.DialFromEnvironment("media", "test")
	if err != nil {
		os.Exit(3)
	}
	if _, err := conn.Receive(); err != nil {
		os.Exit(4)
	}
	_ = os.WriteFile(filepath.Join(os.Getenv("BEAM_TEST_PLANE_DIR"), "pid-"+strconv.Itoa(os.Getpid())), nil, 0o600)
	_ = planeapi.Serve(context.Background(), conn, planeapi.Plane{Handler: helperHandler{}, Media: &deadlockedFleet{out: make(chan wcp.MediaControl)},
		CapacityInterval: 50 * time.Millisecond, PingInterval: 50 * time.Millisecond, CapacityStall: 300 * time.Millisecond})
	select {}
}

func TestADeadlockedFleetGetsThePlaneRestarted(t *testing.T) {
	dir := t.TempDir()
	process := &Process{Name: "media", Executable: os.Args[0], Arguments: []string{"-test.run=^TestHelperStalledPlane$"},
		Environment:  append(os.Environ(), "BEAM_TEST_STALLED_PLANE=1", "BEAM_TEST_PLANE_DIR="+dir),
		SocketDir:    filepath.Join(t.TempDir(), "planes"),
		ReadyTimeout: 30 * time.Second, Stdout: io.Discard, Stderr: io.Discard}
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
	eventually(t, "the stuck plane is restarted", func() bool {
		status, _ := nodePlanes.Status("media")
		return status.Restarts >= 1 && strings.Contains(status.LastError, "stuck")
	})
}
