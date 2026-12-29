package rooms

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

var allRooms = []string{"room.datagram", "room.command", "room.message", contracts.RoomMessageDirectCapability,
	"room.stream", contracts.RoomStreamDirectCapability, contracts.RoomTransferCapability,
	contracts.RoomTransferDirectCapability, contracts.RoomTransferE2EECapability}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

func directConfig(t *testing.T, capabilities []string) Config {
	t.Helper()
	config := ConfigFromCapabilities(capabilities)
	config.MessageAddress, config.MessageAdvertiseURL = freeAddress(t), "https://127.0.0.1:{port}"
	return config
}

func TestConfigFromCapabilities(t *testing.T) {
	config := ConfigFromCapabilities(allRooms)
	if !config.Datagram || !config.Command || config.Message || !config.DirectMessage || !config.DirectStream ||
		!config.Transfer || !config.TransferDirect || !config.TransferE2EE || config.Storage {
		t.Fatalf("config = %+v", config)
	}
	want := []domain.Kind{domain.KindRoomDatagram, domain.KindRoomMessage, domain.KindRoomCommand, domain.KindRoomStream, domain.KindRoomTransfer}
	if got := config.Kinds(); !slices.Equal(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	relayed := ConfigFromCapabilities([]string{"room.message"})
	if !relayed.Message || relayed.DirectMessage || relayed.Direct() || !relayed.Hosted() {
		t.Fatalf("relayed room.message: %+v", relayed)
	}

	if alone := ConfigFromCapabilities([]string{contracts.RoomTransferCapability, "room.media"}); alone.Hosted() {
		t.Fatalf("room.transfer alone is not hosted: %+v", alone)
	}
}

func TestCapabilitiesAreTheRoomsPlanes(t *testing.T) {
	worker := append([]string{"transfer.multipart", "room.media", "room.media.sfu.v2", "run.seat", "room.transferx"}, allRooms...)
	worker = append(worker, contracts.RoomStorageCapability)
	got := Capabilities(worker)
	want := append(slices.Clone(allRooms), contracts.RoomStorageCapability)
	if !slices.Equal(got, want) {
		t.Fatalf("rooms capabilities = %v, want %v", got, want)
	}
}

func TestCheckFailsClosed(t *testing.T) {
	cases := []struct {
		name         string
		capabilities []string
		edit         func(*Config)
		want         string
	}{
		{"direct without e2ee", []string{contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability}, nil, "must be enabled together"},
		{"endpoints without room.transfer", []string{contracts.RoomTransferDirectCapability, contracts.RoomTransferE2EECapability}, nil, "require room.transfer"},
		{"storage without its flags", []string{contracts.RoomTransferCapability, contracts.RoomStorageCapability}, nil, "requires room-storage-addr"},
		{"https transfer advertise URL", []string{contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability, contracts.RoomTransferE2EECapability},
			func(c *Config) { c.TransferAdvertiseURL = "https://worker.example.com" }, "must be an http:// URL"},
		{"direct without the listener", []string{"room.message", contracts.RoomMessageDirectCapability},
			func(c *Config) { c.MessageAddress = "" }, "require room-message-addr"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			config := ConfigFromCapabilities(test.capabilities)
			config.MessageAddress, config.MessageAdvertiseURL = "127.0.0.1:0", "https://127.0.0.1:{port}"
			if test.edit != nil {
				test.edit(&config)
			}
			if err := config.Check(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Check = %v, want %q", err, test.want)
			}
			if _, err := Build(config, Options{}); err == nil {
				t.Fatal("Build must refuse what Check refuses")
			}
		})
	}
	for _, capabilities := range [][]string{{contracts.RoomMessageDirectCapability}, {contracts.RoomStreamDirectCapability}, {"room.stream"}} {
		if err := CheckCapabilities(capabilities); err == nil {
			t.Fatalf("CheckCapabilities(%v) must fail", capabilities)
		}
	}
}

func TestBuildOwnsTheDirectListener(t *testing.T) {
	config := directConfig(t, allRooms)
	plane, err := Build(config, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if plane.Direct == nil || len(plane.Handlers) != len(config.Kinds()) {
		t.Fatalf("plane = %+v", plane)
	}
	for index, handler := range plane.Handlers {
		if handler.Kind() != config.Kinds()[index] && !slices.Contains(config.Kinds(), handler.Kind()) {
			t.Fatalf("handler %d serves %s", index, handler.Kind())
		}
	}
	listening(t, config.MessageAddress, true)
	if err := plane.Close(); err != nil {
		t.Fatal(err)
	}
	closes(t, config.MessageAddress)

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	config.MessageAddress = taken.Addr().String()
	if _, err := Build(config, Options{}); err == nil || !strings.Contains(err.Error(), "room-message-addr") {
		t.Fatalf("a taken port: %v", err)
	}
}

func TestBuildMountsOnASharedListener(t *testing.T) {
	config := directConfig(t, allRooms)
	shared := roomworkloadhandlers.NewDirectServer(roomworkloadhandlers.DirectServerConfig{
		ListenAddress: config.MessageAddress, AdvertiseURL: config.MessageAdvertiseURL})
	if err := shared.Listen(); err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	plane, err := Build(config, Options{SharedDirect: shared})
	if err != nil {
		t.Fatal(err)
	}
	if plane.Direct != shared {
		t.Fatal("the plane must mount on the shared listener")
	}
	_ = plane.Close()
	listening(t, config.MessageAddress, true)
}

func TestBuildIsolatesRelayedHandlers(t *testing.T) {
	config := ConfigFromCapabilities([]string{"room.datagram", "room.message", "room.command"})
	config.Isolate = true
	plane, err := Build(config, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close()
	if plane.Direct != nil || len(plane.Handlers) != 3 {
		t.Fatalf("plane = %+v", plane)
	}
	for _, handler := range plane.Handlers {
		if _, ok := handler.(*roomworkloadhandlers.Handler); ok {
			t.Fatalf("%s must run in a subsystem child", handler.Kind())
		}
	}
}

func TestServePlaneRoutesByKindAndOwnsItsListeners(t *testing.T) {
	config := directConfig(t, allRooms)
	session, served := servePlane(t, config)
	if err := session.Configure(config); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Ready():
	case <-time.After(10 * time.Second):
		t.Fatalf("the rooms plane never said ready: %v", session.Err())
	}
	listening(t, config.MessageAddress, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, kind := range config.Kinds() {
		err := session.Validate(ctx, domain.Spec{Kind: kind, Payload: []byte(`{}`)})
		if err == nil || strings.Contains(err.Error(), "does not run") {
			t.Fatalf("%s must reach its handler and be refused there: %v", kind, err)
		}
	}
	if err := session.Validate(ctx, domain.Spec{Kind: domain.KindRoomMedia}); err == nil || !strings.Contains(err.Error(), "does not run room.media") {
		t.Fatalf("room.media is not the rooms plane's: %v", err)
	}
	_ = session.Close()
	select {
	case err := <-served:
		if err == nil || !errors.Is(err, planeapi.ErrPlaneGone) && !strings.Contains(err.Error(), "closed") {
			t.Logf("served: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the plane did not stop with its node")
	}
	closes(t, config.MessageAddress)
}

func TestServePlaneReportsAFailedBuild(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	config := directConfig(t, allRooms)
	config.MessageAddress = taken.Addr().String()
	session, served := servePlane(t, config)
	if err := session.Configure(config); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
		if !strings.Contains(session.Err().Error(), "room-message-addr") {
			t.Fatalf("failed: %v", session.Err())
		}
	case <-session.Ready():
		t.Fatal("a plane without its listener must not be ready")
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
	}
	if err := <-served; err == nil {
		t.Fatal("ServePlane must return the build error")
	}
}

func servePlane(t *testing.T, config Config) (*planeapi.Session, chan error) {
	t.Helper()
	listener, err := planeapi.Listen(t.TempDir(), PlaneName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	served := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: PlaneName, Secret: listener.Secret(), PID: os.Getpid()})
		if err != nil {
			served <- err
			return
		}
		defer conn.Close()
		served <- ServePlane(ctx, conn)
	}()
	acceptContext, cancelAccept := context.WithTimeout(ctx, 5*time.Second)
	defer cancelAccept()
	conn, _, err := listener.Accept(acceptContext)
	if err != nil {
		t.Fatal(err)
	}
	session := planeapi.NewSession(conn, PlaneName, planeapi.SessionHooks{})
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	return session, served
}

func listening(t *testing.T, address string, want bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if conn != nil {
		_ = conn.Close()
	}
	if (err == nil) != want {
		t.Fatalf("listener on %s: %v, want serving=%v", address, err, want)
	}
}

func closes(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("the listener on %s still accepts", address)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRoomNetRelaysOwnTheirQUICListener(t *testing.T) {
	capabilities := []string{"room.net", contracts.RoomNetDirectCapability}
	if err := CheckCapabilities(capabilities); err != nil {
		t.Fatal(err)
	}
	for _, alone := range [][]string{{"room.net"}, {contracts.RoomNetDirectCapability}} {
		if err := CheckCapabilities(alone); err == nil {
			t.Fatalf("CheckCapabilities(%v) must fail", alone)
		}
	}
	if got := Capabilities(append([]string{"room.media", "room.network"}, capabilities...)); !slices.Equal(got, capabilities) {
		t.Fatalf("rooms capabilities = %v", got)
	}
	config := ConfigFromCapabilities(capabilities)
	if !config.DirectNet || config.Direct() || !config.Hosted() || !slices.Equal(config.Kinds(), []domain.Kind{domain.KindRoomNet}) {
		t.Fatalf("config = %+v, kinds %v", config, config.Kinds())
	}
	for name, edit := range map[string]func(*Config){
		"no listen address":     func(c *Config) { c.NetAddress = "" },
		"no advertise address":  func(c *Config) { c.NetAdvertiseAddress = "" },
		"unspecified advertise": func(c *Config) { c.NetAdvertiseAddress = "0.0.0.0:{port}" },
	} {
		invalid := config
		invalid.NetAddress, invalid.NetAdvertiseAddress = "127.0.0.1:0", "relay.example.net:{port}"
		edit(&invalid)
		if err := invalid.Check(); err == nil || !strings.Contains(err.Error(), "room-net-addr") {
			t.Fatalf("%s: Check = %v", name, err)
		}
	}
	config.NetAddress, config.NetAdvertiseAddress = "127.0.0.1:0", "relay.example.net:{port}"
	plane, err := Build(config, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if plane.Net == nil || plane.Direct != nil || len(plane.Handlers) != 1 || plane.Handlers[0].Kind() != domain.KindRoomNet {
		t.Fatalf("plane = %+v", plane)
	}
	bound := plane.Net.LocalAddr()
	if bound == nil {
		t.Fatal("the room network listener is not bound")
	}
	if err := plane.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err := net.ListenPacket("udp", bound.String())
	if err != nil {
		t.Fatalf("the room network listener still holds %s: %v", bound, err)
	}
	_ = conn.Close()
}
