package main

import (
	"errors"
	"flag"
	"slices"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/worker/node"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func operatorFlags(t *testing.T, arguments ...string) *planeOperatorFlags {
	t.Helper()
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	ops := registerPlaneOperatorFlags(flags)
	if err := flags.Parse(arguments); err != nil {
		t.Fatal(err)
	}
	return ops
}

func TestPlaneOperatorFlags(t *testing.T) {
	ops := operatorFlags(t, "--planes", "media=off, tunnels=OFF,rooms=on", "--plane-memory", "media=4GiB,rooms=max,transfer=512MiB",
		"--plane-cpu", "media=2500,compute=max", "--plane-drain-timeout", "5m")
	if err := ops.parse(); err != nil {
		t.Fatal(err)
	}
	if !ops.off["media"] || !ops.off["tunnels"] || ops.off["rooms"] || len(ops.off) != 2 {
		t.Fatalf("off: %v", ops.off)
	}
	if ops.memoryLimits["media"] != 4<<30 || ops.memoryLimits["rooms"] != -1 || ops.memoryLimits["transfer"] != 512<<20 {
		t.Fatalf("memory: %v", ops.memoryLimits)
	}
	if ops.cpuLimits["media"] != 2500 || ops.cpuLimits["compute"] != -1 {
		t.Fatalf("cpu: %v", ops.cpuLimits)
	}
	if ops.cgroups != planeCgroupsOff || ops.drainTimeout.Minutes() != 5 {
		t.Fatalf("cgroups %q drain %s", ops.cgroups, ops.drainTimeout)
	}

	if ops := operatorFlags(t); ops.parse() != nil || len(ops.off) != 0 || len(ops.memoryLimits) != 0 || ops.drainTimeout != defaultPlaneDrainTimeout {
		t.Fatalf("defaults: %+v", ops)
	}
	for _, bad := range [][]string{
		{"--planes", "media"}, {"--planes", "video=off"}, {"--planes", "media=maybe"},
		{"--plane-memory", "media=lots"}, {"--plane-memory", "media=-1GiB"}, {"--plane-cpu", "media=1.5"},
		{"--plane-cpu", "media=5"}, {"--plane-cgroups", "yes"}, {"--plane-drain-timeout", "0s"},
	} {
		if err := operatorFlags(t, bad...).parse(); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	for _, mode := range []string{"on", "auto", "off"} {
		if err := operatorFlags(t, "--plane-cgroups", mode, "--plane-cpu", "media=10").parse(); err != nil {
			t.Errorf("--plane-cgroups %s: %v", mode, err)
		}
	}
	for value, want := range map[string]int64{"1024": 1024, "2G": 2 << 30, "1.5GiB": 3 << 29, "100MB": 100_000_000, "64 KiB": 64 << 10} {
		if got, err := parseByteSize(value); err != nil || got != want {
			t.Errorf("parseByteSize(%q) = %d, %v; want %d", value, got, err, want)
		}
	}
}

func TestStartupPlanes(t *testing.T) {
	capabilities := append([]string{"transfer.multipart", "transfer.source_digest.v1", "storage.probe.relay.v2", "tunnel.http",
		"room.media", contracts.RoomMediaWebRTCCapability}, roomCapabilities...)
	f := &workerFlags{roomMessageAddr: "127.0.0.1:9490", roomMessageAdvertiseURL: "https://worker.example.com:9490",
		mediaPlane: "integrated", mediaAddr: "127.0.0.1:0", mediaAdvertiseURL: "https://worker.example.com:{port}",
		mediaRoles: registerMediaRoleFlags(flag.NewFlagSet("test", flag.ContinueOnError)),
		planeOps:   operatorFlags(t, "--planes", "transfer=off,media=off,rooms=off")}
	rt := &workerRuntime{flags: f, capabilities: slices.Clone(capabilities), mediaConfig: mediaPlaneConfig(f, true)}
	rt.applyStartupPlanes()
	if want := append([]string{"tunnel.http"}, roomCapabilities...); !slices.Equal(rt.capabilities, want) {
		t.Fatalf("capabilities %v, want %v", rt.capabilities, want)
	}
	if rt.mediaConfig.Hosted() {
		t.Fatal("the disabled integrated media plane would still be built")
	}
	if got := rt.startup.integratedOff["transfer"]; !slices.Equal(got, []string{"transfer.multipart", "transfer.source_digest.v1", "storage.probe.relay.v2"}) {
		t.Fatalf("transfer off: %v", got)
	}
	if got := rt.startup.integratedOff[mediaplane.PlaneName]; !slices.Equal(got, []string{"room.media", contracts.RoomMediaWebRTCCapability}) {
		t.Fatalf("media off: %v", got)
	}

	if !slices.Equal(rt.startup.processOff, []string{"rooms"}) {
		t.Fatalf("process planes off: %v", rt.startup.processOff)
	}

	f.transferPlane, f.tunnelsPlane, f.planeOps = "process", "process", operatorFlags(t, "--planes", "transfer=off,tunnels=off")
	rt = &workerRuntime{flags: f, capabilities: slices.Clone(capabilities), mediaConfig: mediaPlaneConfig(f, true)}
	rt.applyStartupPlanes()
	if !slices.Equal(rt.capabilities, capabilities) || !slices.Equal(rt.startup.processOff, []string{"transfer", "tunnels"}) {
		t.Fatalf("transfer and tunnels process off: %v %v", rt.capabilities, rt.startup.processOff)
	}

	seat := []string{"transfer.multipart", "run.seat", "run.streams"}
	computeFlags := &workerFlags{planeOps: operatorFlags(t, "--planes", "compute=off")}
	rt = &workerRuntime{flags: computeFlags, capabilities: slices.Clone(seat)}
	rt.applyStartupPlanes()
	if !slices.Equal(rt.capabilities, seat) || !slices.Equal(rt.startup.processOff, []string{"compute"}) {
		t.Fatalf("compute process off: %v %v", rt.capabilities, rt.startup.processOff)
	}
	computeFlags.computePlane = computePlaneIntegrated
	rt = &workerRuntime{flags: computeFlags, capabilities: slices.Clone(seat)}
	rt.applyStartupPlanes()
	if !slices.Equal(rt.capabilities, []string{"transfer.multipart"}) || len(rt.startup.processOff) != 0 ||
		!slices.Equal(rt.startup.integratedOff["compute"], []string{"run.seat", "run.streams"}) {
		t.Fatalf("compute integrated off: %v %v", rt.capabilities, rt.startup)
	}

	f.mediaPlane, f.planeOps = "process", operatorFlags(t, "--planes", "media=off")
	rt = &workerRuntime{flags: f, capabilities: slices.Clone(capabilities), mediaConfig: mediaPlaneConfig(f, true)}
	rt.applyStartupPlanes()
	if !slices.Equal(rt.capabilities, capabilities) || !slices.Equal(rt.startup.processOff, []string{"media"}) || !rt.mediaConfig.Hosted() {
		t.Fatalf("media process off: %v %v", rt.capabilities, rt.startup.processOff)
	}
}

func TestPlaneOperatorStatusesAndRefusals(t *testing.T) {
	operator := &planeOperator{
		processes: []node.PlaneSpec{
			{Name: "rooms", Capabilities: []string{"room.message"}},
			{Name: "media", Capabilities: []string{"room.media"}},
		},
		capabilities:  []string{"transfer.multipart", "room.message", "room.media", "run.seat"},
		integratedOff: map[string][]string{"tunnels": {"tunnel.http"}},
		processOff:    []string{"media"},
	}
	statuses := operator.PlaneStatuses()
	var names []string
	for _, status := range statuses {
		names = append(names, status.Name+":"+status.Mode+":"+status.State)
	}
	want := []string{"transfer:integrated:ready", "rooms:process:starting", "compute:integrated:ready", "media:process:disabled", "tunnels:integrated:disabled"}
	if !slices.Equal(names, want) {
		t.Fatalf("planes %v, want %v", names, want)
	}
	if transfer := statuses[0]; !slices.Equal(transfer.Advertised, []string{"transfer.multipart"}) || transfer.Operable {
		t.Fatalf("transfer: %+v", transfer)
	}
	if tunnels := statuses[4]; tunnels.Reason != node.ReasonDisabledAtStartup || len(tunnels.Advertised) != 0 {
		t.Fatalf("tunnels: %+v", tunnels)
	}
	for name, want := range map[string]string{"transfer": "restart the Worker with --planes transfer=off",
		"tunnels": "restart the Worker without tunnels=off", "rooms": "still starting"} {
		if _, err := operator.EnablePlane(name); !errors.Is(err, server.ErrPlaneNotOperable) || !strings.Contains(err.Error(), want) {
			t.Errorf("enable %s: %v", name, err)
		}
	}
	if _, err := operator.DisablePlane(t.Context(), "video"); !errors.Is(err, server.ErrUnknownPlane) {
		t.Fatalf("unknown plane: %v", err)
	}
	if _, _, err := operator.DrainPlane(t.Context(), "media", 0, false); !errors.Is(err, server.ErrPlaneNotOperable) {
		t.Fatalf("drain before the host runs: %v", err)
	}
}
