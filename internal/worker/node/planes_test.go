package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
)

type switchedPlane struct {
	crash chan struct{}
	runs  chan int
}

func newSwitchedPlane() *switchedPlane {
	return &switchedPlane{crash: make(chan struct{}), runs: make(chan int, 16)}
}

func (p *switchedPlane) run(ctx context.Context, handle *planes.Handle) error {
	handle.Ready()
	p.runs <- handle.Attempt()
	select {
	case <-p.crash:
		return errors.New("crashed on purpose")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func fastSupervisor() planes.Config {
	return planes.Config{MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
		QuarantineCrashes: 100, Logf: func(string, ...any) {}}
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

var workerCapabilities = []string{"transfer.multipart", "room.media", "room.message", "room.media.sfu.v2", "tunnel.http"}

func mediaDescriptor() planes.Descriptor {
	return planes.Descriptor{Name: "media", Capabilities: []string{"room.media", "room.media.sfu.v2"}}
}

func TestPlanesWithdrawAndRestoreTheMediaCapabilities(t *testing.T) {
	media := newSwitchedPlane()
	var logged []string
	var logMu sync.Mutex
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor(),
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logged = append(logged, format)
			logMu.Unlock()
		}},
		planes.Plane{Descriptor: mediaDescriptor(), Run: media.run})
	if err != nil {
		t.Fatal(err)
	}
	withoutMedia := []string{"transfer.multipart", "room.message", "tunnel.http"}
	if got := nodePlanes.Capabilities(); !slices.Equal(got, withoutMedia) {
		t.Fatalf("before the plane started: %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := nodePlanes.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer nodePlanes.Stop()
	if err := nodePlanes.Enable("media"); err != nil {
		t.Fatal(err)
	}
	if err := nodePlanes.WaitReady(ctx, "media", 0); err != nil {
		t.Fatal(err)
	}
	<-media.runs
	if got := nodePlanes.Capabilities(); !slices.Equal(got, workerCapabilities) {
		t.Fatalf("ready: %v, want every capability in the Worker's order", got)
	}
	drainChanged(nodePlanes)
	media.crash <- struct{}{}

	select {
	case <-nodePlanes.Changed():
	case <-time.After(5 * time.Second):
		t.Fatal("no change signal after the crash")
	}
	if attempt := <-media.runs; attempt != 2 {
		t.Fatalf("restart attempt = %d", attempt)
	}
	eventually(t, "the media capabilities are back", func() bool {
		return slices.Equal(nodePlanes.Capabilities(), workerCapabilities)
	})
	logMu.Lock()
	defer logMu.Unlock()
	if !slices.ContainsFunc(logged, func(line string) bool { return strings.Contains(line, "capabilities=") }) {
		t.Fatalf("no capability line logged: %v", logged)
	}
}

func drainChanged(p *Planes) {
	for {
		select {
		case <-p.Changed():
		default:
			return
		}
	}
}

func TestPlanesWithholdACrashedPlanesCapabilities(t *testing.T) {

	media := newSwitchedPlane()
	config := fastSupervisor()
	config.MinBackoff, config.MaxBackoff, config.QuarantineCrashes = time.Hour, time.Hour, 2
	var changes []planes.Change
	var mu sync.Mutex
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: config, ReleaseAfter: -1},
		planes.Plane{Descriptor: mediaDescriptor(), Run: media.run})
	if err != nil {
		t.Fatal(err)
	}
	nodePlanes.OnChange(func(change planes.Change) {
		mu.Lock()
		changes = append(changes, change)
		mu.Unlock()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	_ = nodePlanes.Enable("media")
	<-media.runs
	media.crash <- struct{}{}
	eventually(t, "the plane crashed", func() bool {
		status, _ := nodePlanes.Status("media")
		return status.State == planes.StateCrashed
	})
	if got := nodePlanes.Capabilities(); slices.Contains(got, "room.media") || slices.Contains(got, "room.media.sfu.v2") {
		t.Fatalf("a crashed plane's capabilities are advertised: %v", got)
	}

	eventually(t, "the listener saw the crash", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(changes) > 0 && changes[len(changes)-1].To == planes.StateCrashed
	})
}

func TestPlanesQuarantineLeavesTheOtherPlanesAndIsReleased(t *testing.T) {
	media, other := newSwitchedPlane(), newSwitchedPlane()
	config := fastSupervisor()
	config.QuarantineCrashes = 2
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: config, ReleaseAfter: 50 * time.Millisecond},
		planes.Plane{Descriptor: mediaDescriptor(), Run: media.run},
		planes.Plane{Descriptor: planes.Descriptor{Name: "tunnels", Capabilities: []string{"tunnel.http"}}, Run: other.run})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	if err := nodePlanes.Enable("media", "tunnels"); err != nil {
		t.Fatal(err)
	}
	<-media.runs
	<-other.runs
	media.crash <- struct{}{}
	<-media.runs
	media.crash <- struct{}{}
	eventually(t, "the media plane is quarantined", func() bool {
		status, _ := nodePlanes.Status("media")
		return status.State == planes.StateQuarantined
	})
	got := nodePlanes.Capabilities()
	if !slices.Equal(got, []string{"transfer.multipart", "room.message", "tunnel.http"}) {
		t.Fatalf("quarantined media: %v", got)
	}
	if status, _ := nodePlanes.Status("tunnels"); status.State != planes.StateReady || status.Restarts != 0 {
		t.Fatalf("the other plane was touched: %+v", status)
	}

	select {
	case <-media.runs:
	case <-time.After(5 * time.Second):
		t.Fatal("the quarantined plane was not enabled again")
	}
	eventually(t, "the media capabilities are back", func() bool {
		return slices.Equal(nodePlanes.Capabilities(), workerCapabilities)
	})
}

func TestWaitReadyFailsWhenTheFirstStartFails(t *testing.T) {
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor()},
		planes.Plane{Descriptor: mediaDescriptor(), Run: func(context.Context, *planes.Handle) error {
			return errors.New("listen tcp :443: address already in use")
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	_ = nodePlanes.Enable("media")
	err = nodePlanes.WaitReady(ctx, "media", 0)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("WaitReady = %v", err)
	}
}

func TestWithdrawTakesTheCapabilitiesOutAtOnce(t *testing.T) {
	media := newSwitchedPlane()
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor(), Logf: func(string, ...any) {}},
		planes.Plane{Descriptor: mediaDescriptor(), Run: media.run})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	_ = nodePlanes.Enable("media")
	<-media.runs
	if err := nodePlanes.WaitReady(ctx, "media", 0); err != nil {
		t.Fatal(err)
	}
	drainChanged(nodePlanes)
	nodePlanes.Withdraw("media")
	if status, _ := nodePlanes.Status("media"); status.State != planes.StateReady {
		t.Fatalf("state = %s", status.State)
	}
	if got := nodePlanes.Capabilities(); slices.Contains(got, "room.media") {
		t.Fatalf("withdrawn plane still advertised: %v", got)
	}
	select {
	case <-nodePlanes.Changed():
	default:
		t.Fatal("no heartbeat signal on withdrawal")
	}

	time.Sleep(20 * time.Millisecond)
	if got := nodePlanes.Capabilities(); slices.Contains(got, "room.media") {
		t.Fatalf("withdrawal undone: %v", got)
	}

	media.crash <- struct{}{}
	<-media.runs
	nodePlanes.Restore("media")
	eventually(t, "the media capabilities are back", func() bool {
		return slices.Equal(nodePlanes.Capabilities(), workerCapabilities)
	})
}

func TestWaitReadyRetriesTheFirstStart(t *testing.T) {
	var runs int
	var mu sync.Mutex
	nodePlanes, err := NewPlanes(Config{Capabilities: workerCapabilities, Supervisor: fastSupervisor(), Logf: func(string, ...any) {}},
		planes.Plane{Descriptor: mediaDescriptor(), Run: func(ctx context.Context, handle *planes.Handle) error {
			mu.Lock()
			runs++
			run := runs
			mu.Unlock()
			if run == 1 {
				return errors.New("listen tcp :443: address already in use")
			}
			handle.Ready()
			<-ctx.Done()
			return ctx.Err()
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = nodePlanes.Start(ctx)
	defer nodePlanes.Stop()
	_ = nodePlanes.Enable("media")
	if err := nodePlanes.WaitReady(ctx, "media", 2); err != nil {
		t.Fatalf("WaitReady with retries = %v", err)
	}
}
