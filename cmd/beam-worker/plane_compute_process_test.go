//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	computeplane "github.com/Beam-Network/beam/internal/worker/planes/compute"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type otherPlaneHandler struct{ dir string }

func (otherPlaneHandler) Kind() domain.Kind          { return domain.KindTransferMultipart }
func (otherPlaneHandler) Validate(domain.Spec) error { return nil }
func (h otherPlaneHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	name := "ran-transfer-" + strconv.Itoa(os.Getpid())
	if delivery.Resumed(ctx) {
		name += "-resumed"
	}
	_ = os.WriteFile(filepath.Join(h.dir, name), nil, 0o600)
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestHelperPlaneProcesses(t *testing.T) {
	name, dir := os.Getenv("BEAM_TEST_PLANE_NAME"), os.Getenv("BEAM_TEST_PLANE_DIR")
	if os.Getenv("BEAM_TEST_PLANE_HELPER") != "1" || name == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "pid-"+name+"-"+strconv.Itoa(os.Getpid())), nil, 0o600)
	conn, err := planeapi.DialFromEnvironment(name, "test")
	if err != nil {
		os.Exit(3)
	}
	if name == computeplane.PlaneName {
		_ = computeplane.ServePlane(context.Background(), conn)
		os.Exit(0)
	}
	var config map[string]string
	if err := planeapi.ReceiveConfig(conn, name, &config); err != nil {
		os.Exit(4)
	}
	_ = planeapi.Serve(context.Background(), conn, planeapi.Plane{Handler: otherPlaneHandler{dir: dir}})
	os.Exit(0)
}

func helperPIDs(t *testing.T, dir, plane string) []int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, entry := range entries {
		if value, ok := strings.CutPrefix(entry.Name(), "pid-"+plane+"-"); ok {
			pid, _ := strconv.Atoi(value)
			pids = append(pids, pid)
		}
	}
	return pids
}

func waitUntil(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seatEvents(progress map[string]string) []runseat.Event {
	var events []runseat.Event
	_ = json.Unmarshal([]byte(progress[runseat.ProgressEvents]), &events)
	return events
}

func TestComputePlaneCrashResumesItsSeatsAndLeavesTheOtherPlanes(t *testing.T) {
	t.Run("own listener", func(t *testing.T) {
		runComputePlaneCrash(t, &workerFlags{runAddr: "127.0.0.1:0", runAdvertiseURL: "https://127.0.0.1:{port}"},
			[]string{runseat.Capability, runseat.StreamsCapability, runseat.RelayCapability})
	})

	t.Run("relayed", func(t *testing.T) {
		runComputePlaneCrash(t, &workerFlags{wcpAddress: testWCPAddress},
			[]string{runseat.Capability, runseat.StreamsCapability, runseat.ServeCapability, runseat.WorkspaceCapability})
	})
}

func runComputePlaneCrash(t *testing.T, flags *workerFlags, compute []string) {
	dir, scratch := t.TempDir(), t.TempDir()

	var downloads atomic.Int32
	release := make(chan struct{})
	registry := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		downloads.Add(1)
		select {
		case <-release:
		case <-request.Context().Done():
		}
		response.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer registry.Close()
	defer close(release)

	host := computeTestHost(t, scratch)
	host.processConfig.ActionRegistryHosts = []string{"127.0.0.1"}
	host.processConfig.ActionCache = filepath.Join(t.TempDir(), "cache")
	host.processConfig.ControlAddress = "127.0.0.1:1"
	host.processConfig.RegistryAuthInline = ""
	flags.actionScratch = scratch
	capabilities := append([]string{"transfer.multipart"}, compute...)
	capabilities = append(capabilities, runseat.CircuitReverseCapability, "room.message")
	computePlane, capabilities, _, err := wireCompute(t, host, flags, capabilities)
	if err != nil || computePlane.process == nil {
		t.Fatalf("process mode: %v", err)
	}
	transfer := node.NewWorkloads("transfer")
	transferSpec := node.PlaneSpec{Name: "transfer", Capabilities: []string{"transfer.multipart"}, Face: transfer,
		Config: func() (any, error) { return map[string]string{}, nil }}
	var logMu sync.Mutex
	var logged []string
	nodeHost, err := node.NewHost(node.HostConfig{Capabilities: capabilities, SocketDir: filepath.Join(t.TempDir(), "planes"),
		Supervisor: planes.Config{MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, QuarantineCrashes: 100, Logf: func(string, ...any) {}},
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logged = append(logged, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
		Process: func(process *node.Process) {
			process.Executable, process.Arguments = os.Args[0], []string{"-test.run=^TestHelperPlaneProcesses$"}
			process.Environment = append(os.Environ(), "BEAM_TEST_PLANE_HELPER=1", "BEAM_TEST_PLANE_DIR="+dir,
				"BEAM_TEST_PLANE_NAME="+process.Name)
			process.ReadyTimeout, process.Stdout, process.Stderr = 30*time.Second, io.Discard, io.Discard
		}}, host.planes[0], transferSpec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := nodeHost.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer nodeHost.Stop()
	nodePlanes := nodeHost.Planes()
	if got := nodePlanes.Capabilities(); !slices.Equal(got, capabilities) {
		t.Fatalf("ready: %v, want %v", got, capabilities)
	}

	seatDirectory := runseat.SeatDirectory(scratch, "att_seat")
	if err := os.MkdirAll(seatDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seatDirectory, "host.json"),
		[]byte(`{"handled":0,"last_seq":0,"ready":true,"running":{"phase":"train","round":1,"step_id":"step_1","invocation_id":"inv_1"},"events":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slot := runseat.SlotAction{Slot: "train", Package: "@beam/train", Version: "1.0.0", ArtifactSHA256: strings.Repeat("a", 64),
		Entrypoint: "action.wasm", RegistryArtifact: contracts.ActionRegistryArtifact{URL: registry.URL + "/action.wasm", MediaType: "application/wasm"},
		Sandbox: contracts.ActionSandbox{Runtime: "wasi", Fuel: 1000}}
	payload, _ := json.Marshal(runseat.Seat{RunID: "drun_1", SeatID: "seat_1", AttemptID: "att_seat", Lifetime: "task", Slots: []runseat.SlotAction{slot}})
	seatSpec := domain.Spec{WorkloadID: "wl_seat", AttemptID: "att_seat", Kind: domain.KindRunSeat, Payload: payload}
	var progressMu sync.Mutex
	var progress []map[string]string
	seatContext := workloadcheckpoint.WithManager(context.Background(),
		&domain.Checkpoint{WorkloadID: seatSpec.WorkloadID, AttemptID: seatSpec.AttemptID, Kind: seatSpec.Kind},
		func(domain.Checkpoint) error { return nil })
	seatContext = workloadprogress.WithReporter(seatContext, func(value map[string]string) {
		progressMu.Lock()
		progress = append(progress, value)
		progressMu.Unlock()
	})
	seatContext, stopSeat := context.WithCancel(seatContext)
	defer stopSeat()
	seatDone := make(chan error, 1)
	seatHandler, err := host.registry.Handler(domain.KindRunSeat)
	if err != nil {
		t.Fatal(err)
	}
	if err := seatHandler.Validate(seatSpec); err != nil {
		t.Fatalf("the compute plane refused the seat: %v", err)
	}
	go func() {
		_, err := seatHandler.Execute(seatContext, seatSpec)
		seatDone <- err
	}()
	transferSpecOf := domain.Spec{WorkloadID: "wl_transfer", AttemptID: "at_1", Kind: domain.KindTransferMultipart}
	transferContext, stopTransfer := context.WithCancel(workloadcheckpoint.WithManager(context.Background(),
		&domain.Checkpoint{WorkloadID: "wl_transfer", AttemptID: "at_1", Kind: domain.KindTransferMultipart},
		func(domain.Checkpoint) error { return nil }))
	defer stopTransfer()
	transferDone := make(chan error, 1)
	go func() {
		_, err := transfer.Handler(domain.KindTransferMultipart).Execute(transferContext, transferSpecOf)
		transferDone <- err
	}()
	computePID, transferPID := helperPIDs(t, dir, computeplane.PlaneName)[0], helperPIDs(t, dir, "transfer")[0]
	waitUntil(t, "the seat downloads its code in the first plane", func() bool { return downloads.Load() == 1 })
	waitUntil(t, "the transfer runs", func() bool {
		_, err := os.Stat(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(transferPID)))
		return err == nil
	})
	reported := func() int {
		progressMu.Lock()
		defer progressMu.Unlock()
		return len(progress)
	}
	waitUntil(t, "the first plane reports the invocation the seat held as failed", func() bool {
		progressMu.Lock()
		defer progressMu.Unlock()
		return len(progress) > 0 && len(seatEvents(progress[len(progress)-1])) == 1
	})
	before := reported()

	if err := syscall.Kill(computePID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the compute capabilities leave at once", func() bool {
		logMu.Lock()
		defer logMu.Unlock()

		return slices.Contains(logged, "plane compute: gone, withdrawn; capabilities=transfer.multipart,"+runseat.CircuitReverseCapability+",room.message")
	})
	waitUntil(t, "a new compute plane process", func() bool { return len(helperPIDs(t, dir, computeplane.PlaneName)) == 2 })
	waitUntil(t, "the compute capabilities are back", func() bool { return slices.Equal(nodePlanes.Capabilities(), capabilities) })
	waitUntil(t, "the seat resumes in the new plane and downloads its code again", func() bool { return downloads.Load() == 2 })
	waitUntil(t, "the resumed seat reports", func() bool { return reported() > before })

	progressMu.Lock()
	first, last := progress[before-1], progress[len(progress)-1]
	progressMu.Unlock()
	for _, value := range []map[string]string{first, last} {
		events := seatEvents(value)
		if len(events) != 1 || events[0].Seq != 1 || events[0].Kind != runseat.EventTaskResult || events[0].TaskResult == nil ||
			events[0].TaskResult.Failure == nil || events[0].TaskResult.Failure.Code != "sandbox_failed" || !events[0].TaskResult.Failure.Retryable {
			t.Fatalf("seat events %s, want one retryable sandbox_failed of the invocation it held", value[runseat.ProgressEvents])
		}
	}
	if status, _ := nodePlanes.Status("transfer"); status.State != planes.StateReady || status.Restarts != 0 {
		t.Fatalf("the transfer plane was touched: %+v", status)
	}
	if pids := helperPIDs(t, dir, "transfer"); len(pids) != 1 || syscall.Kill(pids[0], 0) != nil {
		t.Fatalf("the transfer plane process: %v", pids)
	}
	for _, done := range []chan error{seatDone, transferDone} {
		select {
		case err := <-done:
			t.Fatalf("a workload ended with the compute plane's crash: %v", err)
		default:
		}
	}
	stopSeat()
	stopTransfer()
	for _, done := range []chan error{seatDone, transferDone} {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("a cancelled workload did not end")
		}
	}
}
