package node

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type kindHelper struct {
	kind  domain.Kind
	plane string
	dir   string
}

func (h kindHelper) Kind() domain.Kind        { return h.kind }
func (kindHelper) Validate(domain.Spec) error { return nil }
func (h kindHelper) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	name := "ran-" + h.plane + "-" + strconv.Itoa(os.Getpid())
	if delivery.Resumed(ctx) {
		name += "-resumed"
	}
	_ = os.WriteFile(filepath.Join(h.dir, name), nil, 0o600)
	<-ctx.Done()
	return domain.Result{}, ctx.Err()
}

func TestHelperKindPlaneProcess(t *testing.T) {
	if os.Getenv("BEAM_TEST_KIND_PLANE") != "1" {
		return
	}
	name, dir := os.Getenv("BEAM_TEST_PLANE_NAME"), os.Getenv("BEAM_TEST_PLANE_DIR")
	conn, err := planeapi.DialFromEnvironment(name, "test")
	if err != nil {
		os.Exit(3)
	}
	var config struct {
		Plane string `json:"plane"`
	}
	if err := planeapi.ReceiveConfig(conn, name, &config); err != nil || config.Plane != name {
		_ = conn.Send(planeapi.Frame{Type: planeapi.FrameFailed, Error: "unexpected configuration"})
		os.Exit(4)
	}
	_ = os.WriteFile(filepath.Join(dir, "pid-"+name+"-"+strconv.Itoa(os.Getpid())), nil, 0o600)
	handler := kindHelper{kind: domain.Kind(os.Getenv("BEAM_TEST_PLANE_KIND")), plane: name, dir: dir}
	_ = planeapi.Serve(context.Background(), conn, planeapi.Plane{Handler: handler})
	os.Exit(0)
}

func kindPlaneSpec(name string, kind domain.Kind, capabilities ...string) (PlaneSpec, *Workloads) {
	workloads := NewWorkloads(name)
	return PlaneSpec{Name: name, Capabilities: capabilities, Face: workloads,
		Config: func() (any, error) { return map[string]string{"plane": name}, nil }}, workloads
}

func kindPlanePIDs(t *testing.T, dir, plane string) []int {
	t.Helper()
	return readPIDs(t, dir, "pid-"+plane+"-")
}

var hostCapabilities = []string{"transfer.multipart", "transfer.distribute", "room.media", "room.message", "tunnel.http", "tunnel.tcp"}

func TestHostRestartsOnePlaneAndLeavesTheOther(t *testing.T) {
	dir := t.TempDir()
	transferSpec, transferWorkloads := kindPlaneSpec("transfer", domain.KindTransferMultipart, "transfer.multipart", "transfer.distribute")
	tunnelsSpec, tunnelsWorkloads := kindPlaneSpec("tunnels", domain.KindTunnelHTTP, "tunnel.http", "tunnel.tcp")
	media := NewMediaPlane()
	mediaSpec := PlaneSpec{Name: "media", Capabilities: []string{"room.media"}, Face: media, Hooks: media.Hooks(),
		EnvironmentPrefixes: []string{MediaEnvironmentPrefix},
		Config:              func() (any, error) { return map[string]string{"plane": "media"}, nil }}
	kinds := map[string]domain.Kind{"transfer": domain.KindTransferMultipart, "tunnels": domain.KindTunnelHTTP, "media": domain.KindRoomMedia}
	var logMu sync.Mutex
	var logged []string
	host, err := NewHost(HostConfig{Capabilities: hostCapabilities, SocketDir: filepath.Join(t.TempDir(), "planes"),
		Supervisor: fastSupervisor(), Logf: func(format string, args ...any) {
			logMu.Lock()
			logged = append(logged, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
		Process: func(process *Process) {
			process.Executable, process.Arguments = os.Args[0], []string{"-test.run=^TestHelperKindPlaneProcess$"}
			process.Environment = append(os.Environ(), "BEAM_TEST_KIND_PLANE=1", "BEAM_TEST_PLANE_DIR="+dir,
				"BEAM_TEST_PLANE_NAME="+process.Name, "BEAM_TEST_PLANE_KIND="+string(kinds[process.Name]))
			process.ReadyTimeout, process.Stdout, process.Stderr = 30*time.Second, io.Discard, io.Discard
		}}, transferSpec, tunnelsSpec, mediaSpec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()
	nodePlanes := host.Planes()
	if got := nodePlanes.Capabilities(); !slices.Equal(got, hostCapabilities) {
		t.Fatalf("ready: %v", got)
	}
	run := func(workloads *Workloads, kind domain.Kind, id string) (context.CancelFunc, chan error) {
		spec := domain.Spec{WorkloadID: id, AttemptID: "at_1", Kind: kind}
		workloadContext, stop := context.WithCancel(withCheckpoints(spec))
		done := make(chan error, 1)
		go func() {
			_, err := workloads.Handler(kind).Execute(workloadContext, spec)
			done <- err
		}()
		return stop, done
	}
	stopTransfer, transferDone := run(transferWorkloads, domain.KindTransferMultipart, "wl_transfer")
	defer stopTransfer()
	stopTunnel, tunnelDone := run(tunnelsWorkloads, domain.KindTunnelHTTP, "wl_tunnel")
	defer stopTunnel()
	stopMedia, mediaDone := run(media.workloads, domain.KindRoomMedia, "wl_media")
	defer stopMedia()
	transferPID := kindPlanePIDs(t, dir, "transfer")[0]
	tunnelsPID := kindPlanePIDs(t, dir, "tunnels")[0]
	mediaPID := kindPlanePIDs(t, dir, "media")[0]
	eventually(t, "every workload runs", func() bool {
		return exists(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(transferPID))) &&
			exists(filepath.Join(dir, "ran-tunnels-"+strconv.Itoa(tunnelsPID))) &&
			exists(filepath.Join(dir, "ran-media-"+strconv.Itoa(mediaPID)))
	})

	if err := syscall.Kill(transferPID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the transfer capabilities leave", func() bool {
		logMu.Lock()
		defer logMu.Unlock()
		return slices.Contains(logged, "plane transfer: gone, withdrawn; capabilities=room.media,room.message,tunnel.http,tunnel.tcp")
	})
	eventually(t, "a new transfer plane process", func() bool { return len(kindPlanePIDs(t, dir, "transfer")) == 2 })
	eventually(t, "the transfer capabilities are back", func() bool {
		return slices.Equal(nodePlanes.Capabilities(), hostCapabilities)
	})
	second := slices.DeleteFunc(kindPlanePIDs(t, dir, "transfer"), func(pid int) bool { return pid == transferPID })[0]
	eventually(t, "the transfer resumes in the new plane", func() bool {
		return exists(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(second)+"-resumed"))
	})
	for _, name := range []string{"tunnels", "media"} {
		if status, _ := nodePlanes.Status(name); status.State != planes.StateReady || status.Restarts != 0 {
			t.Fatalf("the %s plane was touched: %+v", name, status)
		}
		if pids := kindPlanePIDs(t, dir, name); len(pids) != 1 || syscall.Kill(pids[0], 0) != nil {
			t.Fatalf("the %s plane process: %v", name, pids)
		}
	}
	for _, done := range []chan error{transferDone, tunnelDone, mediaDone} {
		select {
		case err := <-done:
			t.Fatalf("a workload ended with the transfer plane's crash: %v", err)
		default:
		}
	}
	stopTransfer()
	stopTunnel()
	stopMedia()
	for _, done := range []chan error{transferDone, tunnelDone, mediaDone} {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a cancelled workload did not end")
		}
	}
}

func TestHostFeedsEachFaceItsOwnPlane(t *testing.T) {
	transferSpec, transferWorkloads := kindPlaneSpec("transfer", domain.KindTransferMultipart, "transfer.multipart")
	tunnelsSpec, tunnelsWorkloads := kindPlaneSpec("tunnels", domain.KindTunnelHTTP, "tunnel.http")
	host, err := NewHost(HostConfig{Capabilities: hostCapabilities, Logf: func(string, ...any) {}}, transferSpec, tunnelsSpec)
	if err != nil {
		t.Fatal(err)
	}

	host.Planes().onChange(planes.Change{Plane: "tunnels", From: planes.StateCrashed, To: planes.StateQuarantined, Reason: "3 crashes"})
	spec := domain.Spec{WorkloadID: "wl", AttemptID: "at_1", Kind: domain.KindTunnelHTTP}
	if _, err := tunnelsWorkloads.Execute(withCheckpoints(spec), spec); err == nil || !strings.Contains(err.Error(), "the tunnels plane is quarantined") {
		t.Fatalf("tunnels workload = %v", err)
	}
	ctx, cancel := context.WithTimeout(withCheckpoints(spec), 50*time.Millisecond)
	defer cancel()
	if _, err := transferWorkloads.Execute(ctx, spec); err != context.DeadlineExceeded {
		t.Fatalf("the transfer plane's workload must wait for its own plane: %v", err)
	}
	if err := transferWorkloads.Validate(spec); err == nil || !strings.Contains(err.Error(), "transfer plane is not ready") {
		t.Fatalf("Validate = %v", err)
	}
	if _, err := NewHost(HostConfig{}, PlaneSpec{Name: "faceless"}); err == nil {
		t.Fatal("a plane without a face was accepted")
	}
}

func TestPlaneEnvironmentPrefixesAreNarrow(t *testing.T) {
	host := func(plane string, prefixes ...string) error {
		spec, _ := kindPlaneSpec(plane, domain.KindTransferMultipart)
		spec.EnvironmentPrefixes = prefixes
		_, err := NewHost(HostConfig{Logf: func(string, ...any) {}}, spec)
		return err
	}
	for _, prefix := range []string{"", "BEAM_", "BEAM", "B", "PATH", "beam_transfer_", "BEAM_MEDIA_",
		"BEAM_WORKER_", "BEAM_WCP_", "BEAM_ORCHESTRATOR_", "BEAM_ROOM_STORAGE_", "BEAM_SERVE_"} {
		if host("transfer", prefix) == nil {
			t.Fatalf("the transfer plane got prefix %q", prefix)
		}
	}
	for plane, prefixes := range map[string][]string{"transfer": {"BEAM_TRANSFER_"}, "media": {MediaEnvironmentPrefix},
		"compute": {"BEAM_COMPUTE_", "BEAM_SERVE_", "BEAM_PREDICT_", "BEAM_SANDBOX_", "HF_ENDPOINT"}} {
		if err := host(plane, prefixes...); err != nil {
			t.Fatal(err)
		}
	}
	if host("worker", "BEAM_WORKER_") == nil || host("wcp", "BEAM_WCP_") == nil {
		t.Fatal("a plane named after the node's settings got them")
	}
	t.Setenv("BEAM_WORKER_CONTROL_TOKEN", "control-secret")
	t.Setenv("BEAM_ORCHESTRATOR_DELEGATION", "delegation")
	for _, prefix := range []string{"", "BEAM_", "BEAM_W", "BEAM_WORKER_", "BEAM_ORCHESTRATOR_DEL"} {
		for _, entry := range PlaneEnvironment(prefix) {
			if strings.HasPrefix(entry, "BEAM_WORKER_") || strings.HasPrefix(entry, "BEAM_ORCHESTRATOR_") {
				t.Fatalf("PlaneEnvironment(%q) hands %s to the plane", prefix, entry)
			}
		}
	}
}

func TestNotReadyErrorsAreErrPlaneNotReady(t *testing.T) {
	if !errors.Is(ErrMediaPlaneNotReady, ErrPlaneNotReady) || ErrMediaPlaneNotReady.Error() != "media plane is not ready" {
		t.Fatalf("ErrMediaPlaneNotReady = %v", ErrMediaPlaneNotReady)
	}
	if err := NewMediaPlane().Validate(mediaSpec("wl")); !errors.Is(err, ErrMediaPlaneNotReady) || !errors.Is(err, ErrPlaneNotReady) {
		t.Fatalf("media Validate = %v", err)
	}
	spec := domain.Spec{WorkloadID: "wl", Kind: domain.KindTunnelTCP}
	if err := NewWorkloads("tunnels").Handler(domain.KindTunnelTCP).Validate(spec); !errors.Is(err, ErrPlaneNotReady) {
		t.Fatalf("tunnels Validate = %v", err)
	}
}
