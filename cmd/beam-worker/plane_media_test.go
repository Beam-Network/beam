package main

import (
	"flag"
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/worker/node"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func mediaTestSetup(t *testing.T, mode string, capabilities []string) (*mediaPlane, runtime.Handler) {
	t.Helper()
	f := &workerFlags{mediaPlane: mode, mediaAddr: "127.0.0.1:0", mediaAdvertiseURL: "https://worker.example.com:{port}",
		subsystemMode: "integrated", mediaRoles: registerMediaRoleFlags(flag.NewFlagSet("test", flag.ContinueOnError))}
	host := &planeHost{registry: runtime.NewRegistry()}
	t.Cleanup(host.close)
	config := mediaPlaneConfig(f, slices.Contains(capabilities, contracts.RoomMediaWebRTCCapability))
	plane := setupMediaPlane(host, f, capabilities, config)
	handler, err := host.registry.Handler(domain.KindRoomMedia)
	if err != nil {
		return plane, nil
	}
	return plane, handler
}

var webrtcCapabilities = []string{"room.media", contracts.RoomMediaWebRTCCapability}

func TestIntegratedMediaPlaneRunsInTheWorkerProcess(t *testing.T) {
	plane, handler := mediaTestSetup(t, "integrated", webrtcCapabilities)
	if _, ok := handler.(mediaplane.Dispatch); !ok {
		t.Fatalf("room.media handler is %T, want the in-process dispatch", handler)
	}
	if plane.process != nil || plane.mode() != "integrated" {
		t.Fatalf("integrated mode started a plane process face: %+v", plane)
	}
	if plane.binder() != nil {
		t.Fatal("no media roles: the WCP client must hold no media binder")
	}
}

func TestProcessMediaPlaneRegistersTheNodeFace(t *testing.T) {
	plane, handler := mediaTestSetup(t, "process", webrtcCapabilities)
	if _, ok := handler.(*node.MediaPlane); !ok {
		t.Fatalf("room.media handler is %T, want the media plane's node face", handler)
	}
	if plane.mode() != "process" || plane.fleet != nil {
		t.Fatalf("process mode: %+v", plane)
	}
	if plane.binder() != nil {
		t.Fatal("no media roles: the WCP client must hold no media binder, as in integrated mode")
	}
}

func TestLegacyRoomMediaHasNoPlane(t *testing.T) {
	for _, mode := range []string{"process", "integrated"} {
		plane, handler := mediaTestSetup(t, mode, []string{"room.media"})
		if handler == nil || plane.mode() != "" || plane.process != nil {
			t.Fatalf("%s: legacy room.media got %T, mode %q", mode, handler, plane.mode())
		}
	}
}

func TestMediaCapabilitiesAreTheMediaPlanes(t *testing.T) {
	got := mediaCapabilities([]string{"transfer.multipart", "room.media", "room.message", "room.media.webrtc.v1",
		"room.media.sfu.v2", "room.mediax", "run.seat"})
	want := []string{"room.media", "room.media.webrtc.v1", "room.media.sfu.v2"}
	if !slices.Equal(got, want) {
		t.Fatalf("mediaCapabilities = %v, want %v", got, want)
	}
}
