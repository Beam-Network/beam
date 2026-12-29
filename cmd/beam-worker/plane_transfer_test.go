package main

import (
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/domain"
	distributionhandler "github.com/Beam-Network/beam/internal/workload/handlers/distribution"
	transferhandler "github.com/Beam-Network/beam/internal/workload/handlers/transfer"
	tunnelhandler "github.com/Beam-Network/beam/internal/workload/handlers/tunnel"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

var planeTestCapabilities = []string{"transfer.multipart", "transfer.multipart.fanout.v1", "transfer.authenticated_part.v1",
	"transfer.source_digest.v1", "transfer.distribute", "room.transfer", "storage.probe.relay.v2", "tunnel.http", "tunnel.tcp"}

func planeTestHost(subsystemMode string) *planeHost {
	return &planeHost{registry: runtime.NewRegistry(), processMode: subsystemMode == "process",
		processConfig: subsystem.Config{ControlAddress: "127.0.0.1:8780", ControlToken: "token"}}
}

func handlerOf(t *testing.T, host *planeHost, kind domain.Kind) runtime.Handler {
	t.Helper()
	handler, err := host.registry.Handler(kind)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

var transferKinds = []domain.Kind{domain.KindTransferMultipart, domain.KindTransferSourceDigest, domain.KindTransferDistribute}

func TestProcessTransferPlaneRegistersTheNodeFace(t *testing.T) {
	host := planeTestHost("process")
	f := &workerFlags{transferPlane: "process", environment: "dev"}
	plane := setupTransferPlane(host, f, planeTestCapabilities, "wk_test", func() *circuit.Service { return nil })
	if plane.process == nil || plane.mode() != "process" {
		t.Fatalf("process mode: %+v", plane)
	}
	for _, kind := range transferKinds {
		switch handlerOf(t, host, kind).(type) {
		case *transferhandler.Handler, *transferhandler.SourceDigestHandler, *distributionhandler.Handler, *subsystem.ProcessHandler:
			t.Fatalf("%s runs in the Worker process", kind)
		}
	}
	if len(host.planes) != 1 || host.planes[0].Name != "transfer" {
		t.Fatalf("planes = %+v", host.planes)
	}
	spec := host.planes[0]
	want := []string{"transfer.multipart", "transfer.multipart.fanout.v1", "transfer.authenticated_part.v1",
		"transfer.source_digest.v1", "transfer.distribute", "storage.probe.relay.v2"}
	if !slices.Equal(spec.Capabilities, want) {
		t.Fatalf("capabilities = %v", spec.Capabilities)
	}
	if _, ok := spec.Face.(*node.TransferPlane); !ok {
		t.Fatalf("face = %T", spec.Face)
	}
	config, err := spec.Config()
	if err != nil {
		t.Fatal(err)
	}
	if got := plane.config; got.ControlAddress != "127.0.0.1:8780" || got.Relay == nil || got.Relay.WorkerID != "wk_test" ||
		!got.Process || !got.Multipart || !got.SourceDigest || !got.Distribute || config == nil {
		t.Fatalf("config = %+v", got)
	}
}

func TestIntegratedTransferPlaneRunsInTheWorkerProcess(t *testing.T) {
	for _, mode := range []string{"process", "integrated"} {
		host := planeTestHost(mode)
		plane := setupTransferPlane(host, &workerFlags{transferPlane: "integrated", environment: "dev"}, planeTestCapabilities, "wk_test",
			func() *circuit.Service { return nil })
		if plane.process != nil || plane.mode() != "integrated" || len(host.planes) != 0 {
			t.Fatalf("%s: %+v, planes %d", mode, plane, len(host.planes))
		}
		for _, kind := range transferKinds {
			handler := handlerOf(t, host, kind)
			_, isolated := handler.(*subsystem.ProcessHandler)
			if isolated != (mode == "process") {
				t.Fatalf("subsystem mode %s: %s is %T", mode, kind, handler)
			}
		}
	}
}

func TestTunnelsPlaneModes(t *testing.T) {
	host := planeTestHost("integrated")
	if mode := setupTunnelsPlane(host, &workerFlags{tunnelsPlane: "process"}, planeTestCapabilities); mode != "process" {
		t.Fatalf("mode = %q", mode)
	}
	if len(host.planes) != 1 || host.planes[0].Name != "tunnels" || !slices.Equal(host.planes[0].Capabilities, []string{"tunnel.http", "tunnel.tcp"}) {
		t.Fatalf("planes = %+v", host.planes)
	}
	for _, kind := range []domain.Kind{domain.KindTunnelHTTP, domain.KindTunnelTCP} {
		if _, inProcess := handlerOf(t, host, kind).(*tunnelhandler.Handler); inProcess {
			t.Fatalf("%s runs in the Worker process", kind)
		}
	}
	host = planeTestHost("integrated")
	if mode := setupTunnelsPlane(host, &workerFlags{tunnelsPlane: "integrated"}, planeTestCapabilities); mode != "integrated" || len(host.planes) != 0 {
		t.Fatalf("integrated: %q, %d planes", mode, len(host.planes))
	}
	if _, inProcess := handlerOf(t, host, domain.KindTunnelTCP).(*tunnelhandler.Handler); !inProcess {
		t.Fatal("integrated tunnels do not run in the Worker process")
	}
	if mode := setupTunnelsPlane(planeTestHost("process"), &workerFlags{tunnelsPlane: "process"}, []string{"transfer.multipart"}); mode != "" {
		t.Fatalf("no tunnels: %q", mode)
	}
}

func TestTheControlTokenReachesTheTransferPlaneOnlyForDistribution(t *testing.T) {
	without := slices.DeleteFunc(slices.Clone(planeTestCapabilities), func(capability string) bool { return capability == "transfer.distribute" })
	plane := setupTransferPlane(planeTestHost("process"), &workerFlags{transferPlane: "process", environment: "dev"}, without, "wk_test",
		func() *circuit.Service { return nil })
	if plane.config.ControlAddress != "" || plane.config.ControlToken != "" {
		t.Fatalf("a transfer plane without distribution got the control API: %+v", plane.config)
	}
	plane = setupTransferPlane(planeTestHost("process"), &workerFlags{transferPlane: "process", environment: "dev"}, planeTestCapabilities, "wk_test",
		func() *circuit.Service { return nil })
	if plane.config.ControlAddress == "" || plane.config.ControlToken != "token" {
		t.Fatalf("distribution misses the control API: %+v", plane.config)
	}
}

func TestEveryPlaneHasAServer(t *testing.T) {
	for _, name := range []string{"media", "rooms", "transfer", "tunnels"} {
		if planeServers[name] == nil {
			t.Fatalf("no server for the %s plane", name)
		}
	}
}
