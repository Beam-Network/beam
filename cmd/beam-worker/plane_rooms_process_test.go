//go:build unix

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	roomsplane "github.com/Beam-Network/beam/internal/worker/planes/rooms"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func TestHelperRoomsPlaneProcess(t *testing.T) {
	name := os.Getenv("BEAM_TEST_ROOMS_PLANE")
	if name == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(os.Getenv("BEAM_TEST_PLANE_DIR"), "pid-"+name+"-"+strconv.Itoa(os.Getpid())), nil, 0o600)
	conn, err := planeapi.DialFromEnvironment(name, "test")
	if err != nil {
		os.Exit(3)
	}
	if name == roomsplane.PlaneName {
		_ = roomsplane.ServePlane(context.Background(), conn)
		os.Exit(0)
	}
	var config map[string]string
	if err := planeapi.ReceiveConfig(conn, name, &config); err != nil {
		os.Exit(4)
	}
	_ = planeapi.Serve(context.Background(), conn, planeapi.Plane{Handler: idleHandler{kind: domain.KindRoomMedia}})
	os.Exit(0)
}

type idleHandler struct{ kind domain.Kind }

func (h idleHandler) Kind() domain.Kind        { return h.kind }
func (idleHandler) Validate(domain.Spec) error { return nil }
func (idleHandler) Execute(ctx context.Context, _ domain.Spec) (domain.Result, error) {
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func freeTestAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

func accepting(address string) bool {
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if conn != nil {
		_ = conn.Close()
	}
	return err == nil
}

func waitFor(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func planePIDs(t *testing.T, dir, plane string) []int {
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

func directMessageSpec(t *testing.T) domain.Spec {
	t.Helper()
	expires := time.Now().UTC().Add(5 * time.Minute)
	lease := func(id, role, target string) contracts.RoomPathLease {
		return contracts.RoomPathLease{PathID: id, Role: role, TargetMemberID: target, Protocol: "http",
			Endpoints: []contracts.HTTPEndpoint{{URL: "https://worker.invalid/" + id}}, ExpiresAt: expires}
	}
	payload, err := json.Marshal(contracts.RoomWorkerSpec[contracts.MessageUnitDetails]{Schema: contracts.RoomWorkloadSchema,
		Identity: contracts.RoomWorkloadIdentity{WorkloadID: "workload-1", Kind: domain.KindRoomMessage,
			RoomID: "room-1", ChannelID: "channel-1", SourceMemberID: "source", TargetSnapshot: 1,
			AuthorizationEpoch: 1, PlanEpoch: 1, UnitID: "unit-1", Epoch: 1, Attempt: 1,
			WorkerID: "worker-1", ExpiresAt: expires},
		Source:  lease("source", "source", ""),
		Targets: []contracts.RoomWorkerTarget{{MemberID: "target-a", Path: lease("target-a", "target", "target-a")}},
		Details: contracts.MessageUnitDetails{MessageID: "message-1", ContentType: "application/json", SizeBytes: 10}})
	if err != nil {
		t.Fatal(err)
	}
	return domain.Spec{WorkloadID: "workload-1", AttemptID: "attempt-1", Identity: domain.Identity{WorkerID: "worker-1"},
		Kind: domain.KindRoomMessage, Class: domain.ClassJob, Payload: payload}
}

func TestRoomsPlaneProcessCrashLeavesTheRestRunning(t *testing.T) {
	dir := t.TempDir()
	roomAddress, runAddress := freeTestAddress(t), freeTestAddress(t)
	f := &workerFlags{roomMessageAddr: roomAddress, roomMessageAdvertiseURL: "https://127.0.0.1:{port}",
		runAddr: runAddress, runAdvertiseURL: "https://127.0.0.1:{port}", actionScratch: t.TempDir()}
	capabilities := append([]string{"transfer.multipart", runseat.Capability, runseat.RelayCapability, "room.media"},
		append(slices.Clone(roomCapabilities), defaultRoomCapabilities...)...)
	host := newTestPlaneHost(t)
	capabilities, shared := setupDirectListener(host, f, capabilities, &computePlane{}, &roomsPlane{mode: roomsPlaneProcess})
	rooms, fallback, err := resolveRoomsPlane(f, capabilities)
	if err != nil || fallback != "" || rooms.mode != roomsPlaneProcess || shared != nil {
		t.Fatalf("rooms plane %+v, %q, %v (shared %v)", rooms, fallback, err, shared)
	}
	setupRoomsPlane(host, rooms, capabilities, shared)
	other := node.NewWorkloads("media")
	host.addPlane(node.PlaneSpec{Name: "media", Capabilities: []string{"room.media"}, Face: other,
		Config: func() (any, error) { return map[string]string{}, nil }})
	var logMu sync.Mutex
	var logged []string
	nodeHost, err := node.NewHost(node.HostConfig{Capabilities: capabilities, SocketDir: filepath.Join(t.TempDir(), "planes"),
		Supervisor: planes.Config{MinBackoff: 500 * time.Millisecond, MaxBackoff: time.Second, QuarantineCrashes: 100,
			Logf: func(string, ...any) {}},
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logged = append(logged, strings.SplitN(format, ";", 2)[0])
			logMu.Unlock()
		},
		Process: func(process *node.Process) {
			process.Executable, process.Arguments = os.Args[0], []string{"-test.run=^TestHelperRoomsPlaneProcess$"}
			process.Environment = append(os.Environ(), "BEAM_TEST_ROOMS_PLANE="+process.Name, "BEAM_TEST_PLANE_DIR="+dir)
			process.ReadyTimeout, process.Stdout, process.Stderr = 30*time.Second, io.Discard, io.Discard
		}}, host.planes...)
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
	if !accepting(roomAddress) || !accepting(runAddress) {
		t.Fatal("the rooms and compute listeners must both accept")
	}

	handler, err := host.registry.Handler(domain.KindRoomMessage)
	if err != nil {
		t.Fatal(err)
	}
	spec := directMessageSpec(t)
	if err := handler.Validate(spec); err != nil {
		t.Fatalf("a valid room message is refused: %v", err)
	}
	runtimes := make(chan contracts.RoomMessageRuntime, 8)
	initial := &domain.Checkpoint{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Kind: spec.Kind}
	workloadContext := workloadcheckpoint.WithManager(context.Background(), initial, func(domain.Checkpoint) error { return nil })
	workloadContext = workloadprogress.WithReporter(workloadContext, func(progress map[string]string) {
		var details contracts.MessageProgressDetails
		if json.Unmarshal([]byte(progress["room_progress_details"]), &details) == nil && details.Runtime != nil {
			runtimes <- *details.Runtime
		}
	})
	workloadContext, stopWorkload := context.WithCancel(workloadContext)
	defer stopWorkload()
	done := make(chan error, 1)
	go func() {
		_, err := handler.Execute(workloadContext, spec)
		done <- err
	}()
	var first contracts.RoomMessageRuntime
	select {
	case first = <-runtimes:
	case <-time.After(30 * time.Second):
		t.Fatal("no runtime from the rooms plane")
	}
	_, port, _ := net.SplitHostPort(roomAddress)
	if !strings.Contains(first.BaseURL, ":"+port+"/") {
		t.Fatalf("the runtime %q is not on the rooms listener %s", first.BaseURL, roomAddress)
	}

	roomsPID, otherPID := planePIDs(t, dir, roomsplane.PlaneName)[0], planePIDs(t, dir, "media")[0]
	if err := syscall.Kill(roomsPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rooms capabilities leave", func() bool {
		logMu.Lock()
		defer logMu.Unlock()
		return slices.Contains(logged, "plane %s: gone, withdrawn")
	})
	withdrawn := slices.DeleteFunc(slices.Clone(capabilities), roomsplane.Owns)
	waitFor(t, "the rooms listener closes with its plane", func() bool { return !accepting(roomAddress) })
	if got := nodePlanes.Capabilities(); !slices.Equal(got, withdrawn) && !slices.Equal(got, capabilities) {
		t.Fatalf("during the restart: %v", got)
	}
	if !accepting(runAddress) {
		t.Fatal("compute's listener must not go down with rooms")
	}
	waitFor(t, "a new rooms plane process", func() bool { return len(planePIDs(t, dir, roomsplane.PlaneName)) == 2 })
	waitFor(t, "the rooms capabilities are back", func() bool { return slices.Equal(nodePlanes.Capabilities(), capabilities) })
	waitFor(t, "the rooms listener accepts again", func() bool { return accepting(roomAddress) })

	select {
	case second := <-runtimes:
		if second.TLSCertificateSHA256 == first.TLSCertificateSHA256 || second.SourceAccessToken == first.SourceAccessToken {
			t.Fatal("the resumed session must have a new certificate and tokens")
		}
		if !strings.Contains(second.BaseURL, ":"+port+"/") {
			t.Fatalf("the resumed runtime %q is not on the rooms listener", second.BaseURL)
		}
	case err := <-done:
		t.Fatalf("the room message ended with its plane: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the room message did not resume")
	}

	if status, _ := nodePlanes.Status("media"); status.State != planes.StateReady || status.Restarts != 0 {
		t.Fatalf("the other plane was touched: %+v", status)
	}
	if pids := planePIDs(t, dir, "media"); len(pids) != 1 || pids[0] != otherPID || syscall.Kill(otherPID, 0) != nil {
		t.Fatalf("the other plane's process: %v", pids)
	}
	stopWorkload()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("a cancelled room message did not end")
	}
}
