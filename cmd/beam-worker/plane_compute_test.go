package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/registryauth"
	"github.com/Beam-Network/beam/internal/worker/node"
	computeplane "github.com/Beam-Network/beam/internal/worker/planes/compute"
	computeseat "github.com/Beam-Network/beam/internal/worker/planes/compute/seat"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestComputePlaneMode(t *testing.T) {
	seat := []string{runseat.Capability}
	shared := workerFlags{roomMessageAddr: "0.0.0.0:9480", roomMessageAdvertiseURL: "https://w:9480"}
	own := workerFlags{roomMessageAddr: "0.0.0.0:9480", roomMessageAdvertiseURL: "https://w:9480",
		runAddr: "0.0.0.0:9490", runAdvertiseURL: "https://w:9490"}
	cases := []struct {
		name         string
		flags        workerFlags
		mode         string
		capabilities []string
		want         string
		wantErr      string
	}{
		{"no run seats", own, "", []string{"transfer.multipart"}, "", ""},
		{"default with its own listener", own, "", seat, computePlaneProcess, ""},
		{"default without a listener (serve relay)", workerFlags{}, "", seat, computePlaneProcess, ""},
		{"default sharing the rooms listener stays integrated", shared, "", seat, computePlaneIntegrated, ""},
		{"process sharing the rooms listener fails closed", shared, computePlaneProcess, seat, "", "never shares the rooms listener"},
		{"process with its own listener", own, computePlaneProcess, seat, computePlaneProcess, ""},
		{"integrated rollback", own, computePlaneIntegrated, seat, computePlaneIntegrated, ""},
		{"an unknown mode", own, "subprocess", seat, "", "--compute-plane must be"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			flags := test.flags
			flags.computePlane = test.mode
			got, err := computePlaneMode(&flags, test.capabilities)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("mode %q %v, want %q", got, err, test.want)
			}
		})
	}
}

func computeTestHost(t *testing.T, scratch string) *planeHost {
	t.Helper()
	host := newTestPlaneHost(t)
	host.processConfig = subsystem.Config{ActionScratch: scratch, ControlAddress: "127.0.0.1:8780", ControlToken: "token",
		RegistryAuthInline: "ghcr.io=user:token"}
	return host
}

func wireCompute(t *testing.T, host *planeHost, flags *workerFlags, capabilities []string) (*computePlane, []string, directListeners, error) {
	t.Helper()
	compute := setupComputePlane(host, flags, capabilities, "node_test", 0, nil, nil)
	capabilities, listeners, err := wireDirectListeners(host, flags, capabilities, compute, roomsSharing)
	return compute, capabilities, listeners, err
}

func notReady(t *testing.T, registry *runtime.Registry, kind domain.Kind) {
	t.Helper()
	handler, err := registry.Handler(kind)
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	if err := handler.Validate(domain.Spec{Kind: kind}); !errors.Is(err, node.ErrPlaneNotReady) {
		t.Fatalf("%s is not the compute plane's node face: Validate = %v", kind, err)
	}
}

func TestProcessComputePlaneRegistersTheNodeFace(t *testing.T) {
	scratch := t.TempDir()
	host := computeTestHost(t, scratch)
	flags := &workerFlags{computePlane: computePlaneProcess, roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL,
		runAddr: "127.0.0.1:9490", runAdvertiseURL: "https://127.0.0.1:{port}", actionScratch: scratch, wcpAddress: testWCPAddress}
	capabilities := append(slices.Clone(roomCapabilities), computeCapabilities...)
	capabilities = append(capabilities, runseat.StreamsCapability, runseat.CircuitReverseCapability, "transfer.multipart")
	compute, capabilities, listeners, err := wireCompute(t, host, flags, capabilities)
	if err != nil {
		t.Fatal(err)
	}
	if listeners.run != nil || listeners.relayed != nil || listeners.rooms != nil {
		t.Fatalf("the node binds no compute listener (rooms bind theirs, setupRoomsPlane): %+v", listeners)
	}
	if compute.mode() != computePlaneProcess || compute.process == nil || compute.seatLanes != nil || compute.serveMounts != nil {
		t.Fatalf("process mode: %+v", compute)
	}
	config := *compute.config
	if config.ListenAddress != "127.0.0.1:9490" || !config.Seats || !config.Workspace || !config.Relay || !config.Action.ServeSeats ||
		config.NodeID != "node_test" || config.Action.ControlAddress != "127.0.0.1:8780" || config.Relayed {
		t.Fatalf("plane configuration %+v", config)
	}
	if !contains(capabilities, runseat.ServeRelayCapability) {
		t.Fatalf("run.relay on the plane's listener lists serve.relay: %v", capabilities)
	}
	for _, kind := range []domain.Kind{domain.KindRunSeat, domain.KindRunWorkspace, domain.KindRunRelay} {
		notReady(t, host.registry, kind)
	}

	signal, err := host.registry.Handler(domain.KindRunSignal)
	if _, ok := signal.(*computeseat.SignalHandler); err != nil || !ok {
		t.Fatalf("run.signal runs on %T (%v), want the node's signal handler", signal, err)
	}
	if err := os.MkdirAll(runseat.SeatDirectory(scratch, "attempt-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(runseat.Signal{AttemptID: "attempt-1", Sequence: 1, AckThrough: 0,
		Message: &runseat.Message{Type: runseat.MessageTaskInvoke}})
	signalSpec := domain.Spec{WorkloadID: "sig_attempt-1", AttemptID: "s1-1", Kind: domain.KindRunSignal, Payload: payload}
	if err := signal.Validate(signalSpec); err != nil {
		t.Fatalf("a signal while the compute plane is not ready: %v", err)
	}
	if _, err := signal.Execute(context.Background(), signalSpec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(runseat.InboxDirectory(scratch, "attempt-1"), runseat.InboxMessageName(1))); err != nil {
		t.Fatalf("the signal is not in the seat's inbox: %v", err)
	}
	if len(host.planes) != 1 {
		t.Fatalf("plane specs %+v", host.planes)
	}
	spec := host.planes[0]

	wantCapabilities := []string{runseat.Capability, runseat.ServeCapability, runseat.WorkspaceCapability, runseat.RelayCapability,
		runseat.StreamsCapability, runseat.ServeRelayCapability}
	if spec.Name != computeplane.PlaneName || !slices.Equal(spec.Capabilities, wantCapabilities) {
		t.Fatalf("spec %s withdraws %v, want %v", spec.Name, spec.Capabilities, wantCapabilities)
	}
	if len(spec.Listeners) != 1 || spec.Listeners[0].Address != "127.0.0.1:9490" {
		t.Fatalf("spec listeners %+v", spec.Listeners)
	}
	if !slices.Equal(spec.Environment, []string{registryauth.Environment + "=ghcr.io=user:token"}) {
		t.Fatalf("the inline registry credentials reach the compute plane: %v", spec.Environment)
	}
	for _, prefix := range spec.EnvironmentPrefixes {
		if prefix == "BEAM_" || prefix == "BEAM_MEDIA_" {
			t.Fatalf("the compute plane takes a broad environment prefix %q", prefix)
		}
	}
	sent, err := spec.Config()
	if err != nil || sent.(computeplane.Config).ListenAddress != "127.0.0.1:9490" {
		t.Fatalf("the plane's configuration %+v %v", sent, err)
	}
}

func TestProcessComputePlaneRelayed(t *testing.T) {
	scratch := t.TempDir()
	host := computeTestHost(t, scratch)
	flags := &workerFlags{actionScratch: scratch, wcpAddress: testWCPAddress}
	compute, capabilities, listeners, err := wireCompute(t, host, flags,
		[]string{runseat.Capability, runseat.ServeCapability, runseat.WorkspaceCapability})
	if err != nil {
		t.Fatal(err)
	}
	if listeners.relayed != nil || listeners.run != nil || !compute.config.Relayed || compute.config.Listener() {
		t.Fatalf("relayed process mode: %+v %+v", listeners, compute.config)
	}
	if !contains(capabilities, runseat.ServeRelayedCapability) {
		t.Fatalf("missing serve.relayed: %v", capabilities)
	}
	for _, kind := range []domain.Kind{domain.KindRunSeat, domain.KindRunWorkspace, domain.KindRunServeBack} {
		notReady(t, host.registry, kind)
	}
	if len(host.planes[0].Listeners) != 0 {
		t.Fatalf("a relayed plane binds no listener: %+v", host.planes[0].Listeners)
	}
}

func TestIntegratedComputePlaneRunsInTheWorkerProcess(t *testing.T) {
	for _, subsystemProcess := range []bool{false, true} {
		scratch := t.TempDir()
		host := computeTestHost(t, scratch)
		host.processMode = subsystemProcess
		flags := &workerFlags{computePlane: computePlaneIntegrated, runAddr: testListenAddr, runAdvertiseURL: testAdvertiseURL, actionScratch: scratch}
		compute, _, listeners, err := wireCompute(t, host, flags, []string{runseat.Capability, runseat.ServeCapability})
		if err != nil {
			t.Fatal(err)
		}
		if compute.mode() != computePlaneIntegrated || compute.config != nil || compute.process != nil || len(host.planes) != 0 {
			t.Fatalf("integrated mode: %+v, planes %d", compute, len(host.planes))
		}
		if listeners.run == nil || compute.serveMounts == nil || compute.seatLanes == nil {
			t.Fatalf("the node binds the compute listener: %+v", listeners)
		}
		for _, kind := range []domain.Kind{domain.KindRunSeat, domain.KindRunSignal} {
			handler, err := host.registry.Handler(kind)
			if err != nil {
				t.Fatal(err)
			}
			_, isolated := handler.(*subsystem.ProcessHandler)
			if isolated != subsystemProcess {
				t.Fatalf("--subsystem-mode process=%v: %s runs on %T", subsystemProcess, kind, handler)
			}
			if kind == domain.KindRunSeat && !subsystemProcess {
				if _, ok := handler.(*computeseat.SeatHandler); !ok {
					t.Fatalf("run.seat runs on %T, want the in-process seat handler", handler)
				}
			}
		}
	}
}

func TestComputePlaneCapabilitiesAreTheComputePlanes(t *testing.T) {
	got := computePlaneCapabilities([]string{"transfer.multipart", runseat.Capability, "room.message", runseat.ServeRelayedCapability,
		runseat.CircuitCrossCapability, "room.media", runseat.StreamsCapability, "runner"})

	want := []string{runseat.Capability, runseat.ServeRelayedCapability, runseat.StreamsCapability}
	if !slices.Equal(got, want) {
		t.Fatalf("computePlaneCapabilities = %v, want %v", got, want)
	}
}
