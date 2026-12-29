package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	roomsplane "github.com/Beam-Network/beam/internal/worker/planes/rooms"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

func roomsPlaneFor(t *testing.T, f *workerFlags, capabilities []string, mode string,
	shared *roomworkloadhandlers.DirectServer) *roomsplane.Plane {
	t.Helper()
	flags := *f
	flags.roomsPlane = mode
	plane, _, err := resolveRoomsPlane(&flags, capabilities)
	if err != nil {
		t.Fatal(err)
	}
	setupRoomsPlane(newTestPlaneHost(t), plane, capabilities, shared)
	if mode == roomsPlaneIntegrated && plane.built == nil {
		t.Fatal("integrated mode builds the plane in the Worker process")
	}
	return plane.built
}

var defaultRoomCapabilities = []string{contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability,
	contracts.RoomTransferE2EECapability}

func TestRoomsPlaneMode(t *testing.T) {
	direct := append(slices.Clone(roomCapabilities), defaultRoomCapabilities...)
	shared := workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL}
	own := shared
	own.runAddr, own.runAdvertiseURL = testListenAddr, testAdvertiseURL
	seat := append(slices.Clone(direct), runseat.Capability)
	cases := []struct {
		name         string
		flags        workerFlags
		mode         string
		capabilities []string
		want         string
		fallback     bool
		err          error
	}{
		{"default capabilities", workerFlags{}, "", defaultRoomCapabilities, roomsPlaneProcess, false, nil},
		{"direct rooms without compute", shared, "", direct, roomsPlaneProcess, false, nil},
		{"compute with its own listener", own, "", seat, roomsPlaneProcess, false, nil},
		{"compute shares: default falls back", shared, "", seat, roomsPlaneIntegrated, true, nil},
		{"compute shares: process fails closed", shared, roomsPlaneProcess, seat, "", false, errRoomsPlaneShared},
		{"compute shares: integrated", shared, roomsPlaneIntegrated, seat, roomsPlaneIntegrated, false, nil},
		{"compute on the room listener without direct rooms", shared, roomsPlaneProcess,
			append(slices.Clone(defaultRoomCapabilities), runseat.Capability), roomsPlaneProcess, false, nil},
		{"rollback", workerFlags{}, roomsPlaneIntegrated, defaultRoomCapabilities, roomsPlaneIntegrated, false, nil},
		{"no room workload", workerFlags{}, "", []string{"transfer.multipart", contracts.RoomTransferCapability}, "", false, nil},
		{"unknown mode", workerFlags{}, "separate", defaultRoomCapabilities, "", false, errRoomsPlaneMode},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			flags := test.flags
			flags.roomsPlane = test.mode
			plane, fallback, err := resolveRoomsPlane(&flags, test.capabilities)
			if !errors.Is(err, test.err) {
				t.Fatalf("error %v, want %v", err, test.err)
			}
			if err != nil {
				return
			}
			if plane.mode != test.want || (fallback != "") != test.fallback {
				t.Fatalf("mode %q fallback %q, want %q (fallback %v)", plane.mode, fallback, test.want, test.fallback)
			}
			if test.fallback && !strings.Contains(fallback, "--run-addr") {
				t.Fatalf("the fallback must say how to run the plane process: %q", fallback)
			}
		})
	}
}

func TestRoomsPlaneStartupFailsClosed(t *testing.T) {
	for _, test := range []struct {
		capabilities []string
		want         string
	}{
		{[]string{contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability}, "must be enabled together"},
		{[]string{"room.stream"}, "room.stream requires room.stream.direct.v1"},
		{[]string{"room.message", contracts.RoomMessageDirectCapability}, "require room-message-addr"},
	} {
		for _, mode := range []string{"", roomsPlaneProcess, roomsPlaneIntegrated} {
			_, _, err := resolveRoomsPlane(&workerFlags{roomsPlane: mode}, test.capabilities)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%v in mode %q: %v, want %q", test.capabilities, mode, err, test.want)
			}
		}
	}
}

func TestIntegratedRoomsPlaneRunsInTheWorkerProcess(t *testing.T) {
	f := &workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL,
		actionScratch: t.TempDir()}
	all := append(slices.Clone(roomCapabilities), computeCapabilities...)
	_, listeners, err := wireDirectListeners(newTestPlaneHost(t), f, all, &computePlane{}, roomsSharing)
	if err != nil {
		t.Fatal(err)
	}
	built := roomsPlaneFor(t, f, all, "", listeners.rooms)
	if built.Direct != listeners.run {
		t.Fatal("the integrated rooms plane mounts on the listener compute shares")
	}
	plane, _, _ := resolveRoomsPlane(f, all)
	host := newTestPlaneHost(t)
	setupRoomsPlane(host, plane, all, listeners.rooms)
	handler, err := host.registry.Handler(domain.KindRoomMessage)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := handler.(*roomworkloadhandlers.DirectMessageHandler); !ok {
		t.Fatalf("room.message handler is %T, want the in-process direct handler", handler)
	}
}

func TestProcessRoomsPlaneRegistersTheNodeFace(t *testing.T) {
	f := &workerFlags{roomMessageAddr: "127.0.0.1:9480", roomMessageAdvertiseURL: testAdvertiseURL,
		roomStorageAddr: "127.0.0.1:9481", roomStorageAdvertiseURL: "https://127.0.0.1:{port}"}
	all := append([]string{"transfer.multipart", "room.datagram", "room.media", contracts.RoomStorageCapability},
		append(slices.Clone(roomCapabilities), defaultRoomCapabilities...)...)
	plane, _, err := resolveRoomsPlane(f, all)
	if err != nil || plane.mode != roomsPlaneProcess {
		t.Fatalf("mode %+v, %v", plane, err)
	}
	host := newTestPlaneHost(t)
	setupRoomsPlane(host, plane, all, nil)
	if plane.built != nil || plane.workloads == nil || len(host.planes) != 1 {
		t.Fatalf("process mode: %+v, %d planes", plane, len(host.planes))
	}
	for _, kind := range plane.config.Kinds() {
		handler, err := host.registry.Handler(kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := handler.Validate(domain.Spec{Kind: kind}); err == nil || !strings.Contains(err.Error(), "rooms plane is not ready") {
			t.Fatalf("%s before the plane is ready: %v", kind, err)
		}
	}
	if _, err := host.registry.Handler(domain.KindRoomMedia); err == nil {
		t.Fatal("room.media is not the rooms plane's")
	}
	spec := host.planes[0]
	wantCapabilities := []string{"room.datagram", contracts.RoomStorageCapability, "room.message", contracts.RoomMessageDirectCapability,
		"room.stream", contracts.RoomStreamDirectCapability, contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability,
		contracts.RoomTransferE2EECapability}
	if spec.Name != roomsplane.PlaneName || !slices.Equal(spec.Capabilities, wantCapabilities) {
		t.Fatalf("spec %s %v, want %v", spec.Name, spec.Capabilities, wantCapabilities)
	}
	var listeners []string
	for _, listener := range spec.Listeners {
		listeners = append(listeners, listener.Name+"="+listener.Address)
	}
	if want := []string{"room-message=127.0.0.1:9480", "room-transfer=", "room-storage=127.0.0.1:9481"}; !slices.Equal(listeners, want) {
		t.Fatalf("listeners %v, want %v", listeners, want)
	}
	config, err := spec.Config()
	if err != nil || config.(roomsplane.Config) != plane.config {
		t.Fatalf("config %+v, %v", config, err)
	}
}

func TestRoomsSharedListenerIsDecidedOnce(t *testing.T) {
	shared := &workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL, actionScratch: t.TempDir()}
	own := *shared
	own.runAddr, own.runAdvertiseURL = testListenAddr, testAdvertiseURL
	seat := append(slices.Clone(roomCapabilities), computeCapabilities...)
	for _, test := range []struct {
		name   string
		flags  *workerFlags
		mode   string
		shares bool
	}{
		{"compute on the rooms listener (default)", shared, "", true},
		{"compute on the rooms listener (integrated)", shared, roomsPlaneIntegrated, true},
		{"compute on its own listener", &own, "", false},
		{"compute on its own listener, rooms integrated", &own, roomsPlaneIntegrated, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			flags := *test.flags
			flags.roomsPlane = test.mode
			rooms, _, err := resolveRoomsPlane(&flags, seat)
			if err != nil {
				t.Fatal(err)
			}
			if rooms.sharesListener != test.shares {
				t.Fatalf("sharesListener = %v, want %v (mode %s)", rooms.sharesListener, test.shares, rooms.mode)
			}
			_, listeners, err := wireDirectListeners(newTestPlaneHost(t), &flags, slices.Clone(seat), &computePlane{}, rooms)
			if err != nil {
				t.Fatal(err)
			}
			if (listeners.rooms != nil) != test.shares || (test.shares && listeners.rooms != listeners.run) {
				t.Fatalf("lent %v (compute %v), want lent=%v", listeners.rooms, listeners.run, test.shares)
			}
		})
	}

	if _, _, err := wireDirectListeners(newTestPlaneHost(t), shared, slices.Clone(seat), &computePlane{},
		&roomsPlane{mode: roomsPlaneIntegrated}); !errors.Is(err, errRoomsPlaneShared) {
		t.Fatalf("rooms that do not share: %v", err)
	}
}

func TestRoomsPlaneServesRoomNetworkRelays(t *testing.T) {
	capabilities := []string{"room.net", contracts.RoomNetDirectCapability}
	f := &workerFlags{roomNetAddr: "127.0.0.1:9482", roomNetAdvertiseAddr: "relay.example.net:{port}"}
	plane, _, err := resolveRoomsPlane(f, capabilities)
	if err != nil || plane.mode != roomsPlaneProcess || !plane.config.DirectNet {
		t.Fatalf("plane %+v, %v", plane, err)
	}
	host := newTestPlaneHost(t)
	setupRoomsPlane(host, plane, capabilities, nil)
	if _, err := host.registry.Handler(domain.KindRoomNet); err != nil {
		t.Fatal(err)
	}
	spec := host.planes[0]
	if !slices.Equal(spec.Capabilities, capabilities) || len(spec.Listeners) != 1 ||
		spec.Listeners[0].Name != "room-net" || spec.Listeners[0].Network != "udp" || spec.Listeners[0].Address != "127.0.0.1:9482" {
		t.Fatalf("spec %v %+v", spec.Capabilities, spec.Listeners)
	}
	integrated := roomsPlaneFor(t, &workerFlags{roomNetAddr: "127.0.0.1:0", roomNetAdvertiseAddr: "127.0.0.1:{port}"},
		capabilities, roomsPlaneIntegrated, nil)
	if integrated.Net == nil || integrated.Net.LocalAddr() == nil {
		t.Fatal("the integrated plane binds the room network listener")
	}
	if _, _, err := resolveRoomsPlane(&workerFlags{}, capabilities); err == nil || !strings.Contains(err.Error(), "room-net-addr") {
		t.Fatalf("no listener flags: %v", err)
	}
}
