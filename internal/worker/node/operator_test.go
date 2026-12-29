package node

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func operatorHost(t *testing.T, dir string, adjust func(*HostConfig)) (*Host, *Workloads, *Workloads) {
	t.Helper()
	transferSpec, transferWorkloads := kindPlaneSpec("transfer", domain.KindTransferMultipart, "transfer.multipart", "transfer.distribute")
	tunnelsSpec, tunnelsWorkloads := kindPlaneSpec("tunnels", domain.KindTunnelHTTP, "tunnel.http", "tunnel.tcp")
	kinds := map[string]domain.Kind{"transfer": domain.KindTransferMultipart, "tunnels": domain.KindTunnelHTTP}
	config := HostConfig{Capabilities: hostCapabilities, SocketDir: filepath.Join(t.TempDir(), "planes"),
		Supervisor: fastSupervisor(), Logf: func(string, ...any) {},
		Process: func(process *Process) {
			process.Executable, process.Arguments = os.Args[0], []string{"-test.run=^TestHelperKindPlaneProcess$"}
			process.Environment = append(os.Environ(), "BEAM_TEST_KIND_PLANE=1", "BEAM_TEST_PLANE_DIR="+dir,
				"BEAM_TEST_PLANE_NAME="+process.Name, "BEAM_TEST_PLANE_KIND="+string(kinds[process.Name]))
			process.ReadyTimeout, process.Stdout, process.Stderr = 30*time.Second, io.Discard, io.Discard
		}}
	if adjust != nil {
		adjust(&config)
	}
	host, err := NewHost(config, transferSpec, tunnelsSpec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := host.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Stop)
	return host, transferWorkloads, tunnelsWorkloads
}

func hostStatus(t *testing.T, host *Host, name string) server.PlaneStatus {
	t.Helper()
	status, ok := host.Status(name)
	if !ok {
		t.Fatalf("no plane %s", name)
	}
	return status
}

func runWorkload(workloads *Workloads, kind domain.Kind, id string) (context.CancelFunc, chan error) {
	spec := domain.Spec{WorkloadID: id, AttemptID: "at_1", Kind: kind}
	ctx, stop := context.WithCancel(withCheckpoints(spec))
	done := make(chan error, 1)
	go func() {
		_, err := workloads.Handler(kind).Execute(ctx, spec)
		done <- err
	}()
	return stop, done
}

func TestHostLeavesAPlaneDisabledAtStartupUntilEnabled(t *testing.T) {
	dir := t.TempDir()
	host, _, tunnels := operatorHost(t, dir, func(config *HostConfig) { config.Disabled = []string{"tunnels"} })
	status := hostStatus(t, host, "tunnels")
	if status.State != string(planes.StateDisabled) || status.Reason != ReasonDisabledAtStartup || status.PID != 0 ||
		len(status.Advertised) != 0 || !status.Operable || status.Mode != server.PlaneModeProcess {
		t.Fatalf("tunnels at startup: %+v", status)
	}
	if !slices.Equal(status.Capabilities, []string{"tunnel.http", "tunnel.tcp"}) {
		t.Fatalf("tunnels capabilities: %v", status.Capabilities)
	}
	if pids := kindPlanePIDs(t, dir, "tunnels"); len(pids) != 0 {
		t.Fatalf("a disabled plane started a process: %v", pids)
	}
	if got := host.Planes().Capabilities(); slices.Contains(got, "tunnel.http") || !slices.Contains(got, "transfer.multipart") {
		t.Fatalf("advertised with tunnels off: %v", got)
	}
	if err := tunnels.Validate(domain.Spec{Kind: domain.KindTunnelHTTP}); !errors.Is(err, ErrPlaneNotReady) {
		t.Fatalf("an offer of a disabled plane: %v", err)
	}
	if transfer := hostStatus(t, host, "transfer"); transfer.State != string(planes.StateReady) || transfer.PID == 0 {
		t.Fatalf("transfer: %+v", transfer)
	}

	if err := host.Enable("tunnels"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "tunnels ready", func() bool { return hostStatus(t, host, "tunnels").State == string(planes.StateReady) })
	if got := host.Planes().Capabilities(); !slices.Equal(got, hostCapabilities) {
		t.Fatalf("advertised with tunnels on: %v", got)
	}
	if status := hostStatus(t, host, "tunnels"); status.PID == 0 || !slices.Equal(status.Advertised, []string{"tunnel.http", "tunnel.tcp"}) {
		t.Fatalf("tunnels enabled: %+v", status)
	}
	if err := host.Enable("nothing"); !errors.Is(err, server.ErrUnknownPlane) {
		t.Fatalf("unknown plane: %v", err)
	}
	if _, err := NewHost(HostConfig{Disabled: []string{"nothing"}}, PlaneSpec{Name: "transfer", Face: NewWorkloads("transfer")}); err == nil {
		t.Fatal("an unknown plane disabled at startup was accepted")
	}
}

func TestHostDrainLetsTheRunningWorkloadEndThenStops(t *testing.T) {
	dir := t.TempDir()
	host, transfer, tunnels := operatorHost(t, dir, nil)
	stop, done := runWorkload(transfer, domain.KindTransferMultipart, "wl_drain")
	defer stop()
	pid := hostStatus(t, host, "transfer").PID
	eventually(t, "the workload runs", func() bool { return exists(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(pid))) })

	drainContext, cancelDrain := context.WithCancel(context.Background())
	cancelDrain()
	if err := host.Drain(drainContext, "transfer", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("drain = %v, want it pending", err)
	}
	status := hostStatus(t, host, "transfer")
	if status.State != string(planes.StateDraining) || len(status.Advertised) != 0 {
		t.Fatalf("draining: %+v", status)
	}
	if err := transfer.Validate(domain.Spec{Kind: domain.KindTransferMultipart}); !errors.Is(err, ErrPlaneNotReady) ||
		!strings.Contains(err.Error(), "draining") {
		t.Fatalf("an offer while draining: %v", err)
	}
	if got := host.Planes().Capabilities(); slices.Contains(got, "transfer.multipart") || !slices.Contains(got, "tunnel.http") {
		t.Fatalf("advertised while draining: %v", got)
	}

	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("the running workload ended with the drain: %v", err)
	default:
	}
	stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the workload did not end")
	}
	eventually(t, "the drained plane stops", func() bool {
		status := hostStatus(t, host, "transfer")
		return status.State == string(planes.StateDisabled) && status.Reason == planes.ReasonDrained && status.PID == 0
	})
	if tunnelsStatus := hostStatus(t, host, "tunnels"); tunnelsStatus.State != string(planes.StateReady) {
		t.Fatalf("the tunnels plane was touched: %+v", tunnelsStatus)
	}
	if err := tunnels.Validate(domain.Spec{Kind: domain.KindTunnelHTTP}); err != nil {
		t.Fatalf("tunnels offer: %v", err)
	}
	if err := host.Enable("transfer"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "transfer ready again", func() bool { return hostStatus(t, host, "transfer").State == string(planes.StateReady) })
	if err := transfer.Validate(domain.Spec{Kind: domain.KindTransferMultipart}); err != nil {
		t.Fatalf("an offer after the drain: %v", err)
	}
}

func TestHostDrainTimeoutAndDisableFailTheWorkload(t *testing.T) {
	dir := t.TempDir()
	host, transfer, tunnels := operatorHost(t, dir, nil)
	stop, done := runWorkload(transfer, domain.KindTransferMultipart, "wl_slow")
	defer stop()
	pid := hostStatus(t, host, "transfer").PID
	eventually(t, "the workload runs", func() bool { return exists(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(pid))) })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := host.Drain(ctx, "transfer", 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "drained") {
			t.Fatalf("the workload after the drain timeout: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the workload outlived its drained plane")
	}

	stopTunnel, tunnelDone := runWorkload(tunnels, domain.KindTunnelHTTP, "wl_tunnel")
	defer stopTunnel()
	tunnelsPID := hostStatus(t, host, "tunnels").PID
	eventually(t, "the tunnel runs", func() bool { return exists(filepath.Join(dir, "ran-tunnels-"+strconv.Itoa(tunnelsPID))) })
	if err := host.Disable(ctx, "tunnels"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-tunnelDone:
		if err == nil || !strings.Contains(err.Error(), "disabled") {
			t.Fatalf("the workload of a disabled plane: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the workload outlived its disabled plane")
	}
	if status := hostStatus(t, host, "tunnels"); status.State != string(planes.StateDisabled) || status.Reason != planes.ReasonDisabled {
		t.Fatalf("tunnels after disable: %+v", status)
	}
}

func TestHostDrainOfACrashedPlaneLetsItsWorkloadsResume(t *testing.T) {
	dir := t.TempDir()
	host, transfer, _ := operatorHost(t, dir, func(config *HostConfig) {
		config.Supervisor.MinBackoff, config.Supervisor.MaxBackoff = 300*time.Millisecond, 300*time.Millisecond
	})
	stop, done := runWorkload(transfer, domain.KindTransferMultipart, "wl_resume")
	defer stop()
	first := hostStatus(t, host, "transfer").PID
	eventually(t, "the workload runs", func() bool { return exists(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(first))) })
	if err := syscall.Kill(first, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the plane crashed", func() bool { return hostStatus(t, host, "transfer").State == string(planes.StateCrashed) })
	drainContext, cancelDrain := context.WithCancel(context.Background())
	cancelDrain()
	if err := host.Drain(drainContext, "transfer", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("drain of a crashed plane = %v, want it pending", err)
	}
	if state := hostStatus(t, host, "transfer").State; state != string(planes.StateDraining) {
		t.Fatalf("a drained crashed plane is %s", state)
	}
	var second int
	eventually(t, "the plane restarts, draining", func() bool {
		second = hostStatus(t, host, "transfer").PID
		return second != 0 && second != first
	})
	eventually(t, "the workload resumes in the draining plane", func() bool {
		return exists(filepath.Join(dir, "ran-transfer-"+strconv.Itoa(second)+"-resumed"))
	})
	if status := hostStatus(t, host, "transfer"); status.State != string(planes.StateDraining) || len(status.Advertised) != 0 {
		t.Fatalf("the restarted plane: %+v", status)
	}
	if err := transfer.Validate(domain.Spec{Kind: domain.KindTransferMultipart}); !errors.Is(err, ErrPlaneNotReady) {
		t.Fatalf("a new offer of the draining plane: %v", err)
	}

	stopLate, lateDone := runWorkload(transfer, domain.KindTransferMultipart, "wl_late")
	defer stopLate()
	time.Sleep(200 * time.Millisecond)
	for _, workload := range []chan error{done, lateDone} {
		select {
		case err := <-workload:
			t.Fatalf("a workload of the draining plane ended: %v", err)
		default:
		}
	}
	stop()
	stopLate()
	for _, workload := range []chan error{done, lateDone} {
		select {
		case err := <-workload:
			if err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) || strings.Contains(err.Error(), "drain") {
				t.Fatalf("a workload of the draining plane: %v, want its own cancellation", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a workload did not end")
		}
	}
	eventually(t, "the drained plane stops", func() bool {
		status := hostStatus(t, host, "transfer")
		return status.State == string(planes.StateDisabled) && status.Reason == planes.ReasonDrained && status.PID == 0
	})
}

func TestHostFailsTheWorkloadsOfAPlaneDisabledAtStartup(t *testing.T) {
	dir := t.TempDir()
	host, _, tunnels := operatorHost(t, dir, func(config *HostConfig) { config.Disabled = []string{"tunnels"} })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	spec := domain.Spec{WorkloadID: "wl_resumed", AttemptID: "at_1", Kind: domain.KindTunnelHTTP}
	if _, err := tunnels.Execute(withCheckpoints(spec), spec); err == nil || !strings.Contains(err.Error(), "disabled at startup") {
		t.Fatalf("a workload of a plane disabled at startup: %v", err)
	}
	if err := host.Enable("tunnels"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "tunnels ready", func() bool { return hostStatus(t, host, "tunnels").State == string(planes.StateReady) })
	stop, done := runWorkload(tunnels, domain.KindTunnelHTTP, "wl_after")
	defer stop()
	pid := hostStatus(t, host, "tunnels").PID
	eventually(t, "it runs once enabled", func() bool { return exists(filepath.Join(dir, "ran-tunnels-"+strconv.Itoa(pid))) })
	stop()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the workload did not end")
	}
}

func TestHostDrainOfAQuarantinedPlaneDisablesIt(t *testing.T) {
	dir := t.TempDir()
	host, _, _ := operatorHost(t, dir, func(config *HostConfig) {
		config.Supervisor.QuarantineCrashes = 1
		config.ReleaseAfter = 300 * time.Millisecond
	})
	if err := syscall.Kill(hostStatus(t, host, "tunnels").PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "quarantined", func() bool { return hostStatus(t, host, "tunnels").State == string(planes.StateQuarantined) })
	if err := host.Drain(context.Background(), "tunnels", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	if status := hostStatus(t, host, "tunnels"); status.State != string(planes.StateDisabled) || status.Reason != planes.ReasonDrained || status.PID != 0 {
		t.Fatalf("a drained quarantined plane: %+v", status)
	}
}
