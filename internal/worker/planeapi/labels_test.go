package planeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type sharedWorker struct {
	once  sync.Once
	input chan string
}

func (w *sharedWorker) start(unlabelled bool) {
	w.once.Do(func() {
		serve := func() {
			for value := range w.input {
				if value == "poison" {
					panic("the shared worker hit bad input")
				}
			}
		}
		if unlabelled {
			shared.Go(serve)
		} else {
			go serve()
		}
	})
}

type labelHandler struct {
	dir    string
	worker *sharedWorker
}

func (labelHandler) Kind() domain.Kind          { return domain.KindRoomMedia }
func (labelHandler) Validate(domain.Spec) error { return nil }
func (h labelHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	switch spec.WorkloadID {
	case "wl_a":
		h.worker.start(os.Getenv("BEAM_TEST_SHARED") == "unlabelled")
		_ = os.WriteFile(filepath.Join(h.dir, "a-started"), nil, 0o600)
		if os.Getenv("BEAM_TEST_A_RETURNS") == "1" {
			return domain.Result{Outputs: map[string]string{"a": "done"}}, nil
		}
	case "wl_b":
		h.worker.input <- "poison"
	case "wl_own":
		go func() { panic("its own goroutine hit bad input") }()
	}
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestHelperLabelPlane(t *testing.T) {
	if os.Getenv("BEAM_TEST_LABEL_PLANE") != "1" {
		return
	}
	conn, err := DialFromEnvironment("media", "test")
	if err != nil {
		os.Exit(3)
	}
	handler := labelHandler{dir: os.Getenv("BEAM_TEST_PLANE_DIR"), worker: &sharedWorker{input: make(chan string)}}
	_ = Serve(context.Background(), conn, Plane{Handler: handler})
	os.Exit(0)
}

type labelRun struct {
	errs   map[string]error
	stderr []byte

	crashed string
}

func runLabelPlane(t *testing.T, second string, environment ...string) labelRun {
	t.Helper()
	dir := t.TempDir()
	listener, err := Listen(filepath.Join(t.TempDir(), "planes"), "media")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var stderr bytes.Buffer
	command := exec.Command(os.Args[0], "-test.run=^TestHelperLabelPlane$")
	command.Env = append(append(os.Environ(), "BEAM_TEST_LABEL_PLANE=1", "BEAM_TEST_PLANE_DIR="+dir, "GODEBUG=tracebacklabels=1"),
		append(environment, listener.Environment()...)...)
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = command.Process.Kill()
		<-exited
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := NewSession(conn, "media", SessionHooks{})
	go session.Run()
	defer session.Close()
	select {
	case <-session.Ready():
	case <-ctx.Done():
		t.Fatal("the plane did not get ready")
	}
	var mu sync.Mutex
	errs := map[string]error{}
	var running sync.WaitGroup
	execute := func(workload string) {
		spec := domain.Spec{WorkloadID: workload, AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
		var saved []domain.Checkpoint
		var progress []map[string]string
		running.Add(1)
		go func() {
			defer running.Done()
			_, err := session.Execute(engineContext(spec, &saved, &progress), spec)
			mu.Lock()
			errs[workload] = err
			mu.Unlock()
		}()
	}
	execute("wl_a")
	for !fileExists(filepath.Join(dir, "a-started")) {
		select {
		case <-exited:
			t.Fatalf("the plane exited early:\n%s", stderr.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if slices.Contains(environment, "BEAM_TEST_A_RETURNS=1") {
		running.Wait()
	}
	execute(second)
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("the plane did not crash")
	}
	crashed := CrashedExecution(stderr.Bytes())
	session.Conclude(crashed)
	running.Wait()
	return labelRun{errs: errs, stderr: stderr.Bytes(), crashed: crashed}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func lostOf(t *testing.T, err error) *LostError {
	t.Helper()
	var lost *LostError
	if !errors.As(err, &lost) {
		t.Fatalf("err = %v, want a plane loss", err)
	}
	return lost
}

func TestASharedGoroutineCrashedByAnotherExecutionNeverBlamesItsCreator(t *testing.T) {
	run := runLabelPlane(t, "wl_b", "BEAM_TEST_SHARED=unlabelled")
	if !strings.Contains(string(run.stderr), "the shared worker hit bad input") {
		t.Fatalf("the shared worker did not crash the plane:\n%s", run.stderr)
	}
	if run.crashed != "" {
		t.Fatalf("the crash blamed execution %q, want nobody", run.crashed)
	}
	for _, workload := range []string{"wl_a", "wl_b"} {
		if lost := lostOf(t, run.errs[workload]); lost.Crashed || lost.Attributed {
			t.Fatalf("%s: %+v, want an unattributed loss", workload, lost)
		}
	}
}

func TestACrashOnAGoroutineOfAnEndedExecutionCountsForNoRunningOne(t *testing.T) {
	run := runLabelPlane(t, "wl_b", "BEAM_TEST_A_RETURNS=1")
	if run.errs["wl_a"] != nil {
		t.Fatalf("wl_a = %v, want its result", run.errs["wl_a"])
	}
	if run.crashed != "1" {
		t.Fatalf("the crash names %q, want wl_a's label 1:\n%s", run.crashed, run.stderr)
	}
	if lost := lostOf(t, run.errs["wl_b"]); lost.Crashed || !lost.Attributed {
		t.Fatalf("wl_b: %+v, want another's crash (no loss counted)", lost)
	}
}

func TestACrashOnAnExecutionsOwnGoroutineBlamesIt(t *testing.T) {
	run := runLabelPlane(t, "wl_own")
	if lost := lostOf(t, run.errs["wl_own"]); !lost.Crashed {
		t.Fatalf("wl_own: %+v, want it blamed", lost)
	}
	if lost := lostOf(t, run.errs["wl_a"]); lost.Crashed || !lost.Attributed {
		t.Fatalf("wl_a: %+v, want another's crash", lost)
	}
}

func TestSharedDoClearsTheLabelsOfWhatItStarts(t *testing.T) {
	pprof.Do(context.Background(), pprof.Labels(ExecutionLabel, "7"), func(ctx context.Context) {
		seen := make(chan string, 1)
		shared.Do(func() {
			go func() { seen <- goroutineLabel() }()
		})
		if got := <-seen; got != "" {
			t.Fatalf("a goroutine started through shared.Do carries %q", got)
		}
		inherited := make(chan string, 1)
		go func() { inherited <- goroutineLabel() }()
		if got := <-inherited; got != "7" {
			t.Fatalf("the caller's labels changed: its goroutines carry %q", got)
		}
	})
	defer func() {
		if recover() == nil {
			t.Fatal("a panic in shared.Do was lost")
		}
	}()
	shared.Do(func() { panic("raised again") })
}

type stuckMedia struct {
	calls chan struct{}
	out   chan wcp.MediaControl
}

func (m *stuckMedia) Capacity() *mediacontracts.WorkerCapacity {
	select {
	case m.calls <- struct{}{}:
		return &mediacontracts.WorkerCapacity{WorkerID: "wk_stuck"}
	default:
		select {}
	}
}
func (m *stuckMedia) Outbound() <-chan wcp.MediaControl { return m.out }
func (m *stuckMedia) Deliver(wcp.MediaControl) error    { return nil }

func TestAStuckCapacityFailsThePlane(t *testing.T) {
	media := &stuckMedia{calls: make(chan struct{}, 1), out: make(chan wcp.MediaControl)}
	session := servePlane(t, Plane{Handler: plainHandler(newTestMedia()), Media: media, Logf: func(string, ...any) {},
		CapacityInterval: 50 * time.Millisecond, PingInterval: 50 * time.Millisecond, CapacityStall: 400 * time.Millisecond})
	select {
	case <-session.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a plane whose capacity is stuck stays connected")
	}
	if err := session.Err(); !errors.Is(err, ErrPlaneGone) || !strings.Contains(err.Error(), "stuck") {
		t.Fatalf("err = %v, want the stuck fleet", err)
	}
}

func TestALossToAStuckFleetIsAttributedToNobody(t *testing.T) {
	media := &stuckMedia{calls: make(chan struct{}, 1), out: make(chan wcp.MediaControl)}
	session := servePlane(t, Plane{Handler: plainHandler(newTestMedia()), Media: media, Logf: func(string, ...any) {},
		CapacityInterval: 50 * time.Millisecond, PingInterval: 50 * time.Millisecond, CapacityStall: 400 * time.Millisecond})
	spec := domain.Spec{WorkloadID: "block", AttemptID: "at_1", Kind: domain.KindRoomMedia, Payload: json.RawMessage(`{}`)}
	var saved []domain.Checkpoint
	var progress []map[string]string
	lost := make(chan error, 1)
	go func() {
		_, err := session.Execute(engineContext(spec, &saved, &progress), spec)
		lost <- err
	}()
	select {
	case <-session.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a plane whose capacity is stuck stays connected")
	}
	session.Conclude("")
	select {
	case err := <-lost:
		if loss := lostOf(t, err); loss.Crashed || !loss.Attributed {
			t.Fatalf("loss = %+v, want attributed to nobody", loss)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the execution did not end with its plane")
	}
}

func TestASlowCapacityWithinTheStallKeepsThePlane(t *testing.T) {
	media := &slowMedia{out: make(chan wcp.MediaControl)}
	session := servePlane(t, Plane{Handler: plainHandler(newTestMedia()), Media: media,
		CapacityInterval: 50 * time.Millisecond, PingInterval: 50 * time.Millisecond, CapacityStall: 10 * time.Second})
	select {
	case <-session.Done():
		t.Fatalf("the plane stopped: %v", session.Err())
	case <-time.After(time.Second):
	}
}

func goroutineLabel() string {
	var profile bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&profile, 1)

	for _, record := range strings.Split(profile.String(), "\n\n") {
		if !strings.Contains(record, "planeapi.goroutineLabel") {
			continue
		}
		if match := profileLabel.FindStringSubmatch(record); match != nil {
			return match[1]
		}
		return ""
	}
	return "?"
}

var profileLabel = regexp.MustCompile(`"` + ExecutionLabel + `":"([^"]*)"`)
