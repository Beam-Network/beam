package session_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	mediaplane "github.com/Beam-Network/beam/internal/orchestrator/planes/media"
	roomsplane "github.com/Beam-Network/beam/internal/orchestrator/planes/rooms"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/runs"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/transfers"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/roomtransfer"
	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type hybridCapabilityTransport struct{}

func (hybridCapabilityTransport) Offer(context.Context, string, domain.Spec) (workloadruntime.Decision, error) {
	panic("unexpected offer")
}
func (hybridCapabilityTransport) Commit(context.Context, string, domain.Commit) error {
	panic("unexpected commit")
}
func (hybridCapabilityTransport) Cancel(context.Context, string, string, string) error {
	panic("unexpected cancel")
}
func (hybridCapabilityTransport) Connected(string) bool { return true }
func (hybridCapabilityTransport) UpsertCircuit(context.Context, circuit.Plan) error {
	panic("unexpected circuit")
}
func (hybridCapabilityTransport) RevokeCircuit(context.Context, circuit.Revocation) error {
	panic("unexpected revocation")
}
func (hybridCapabilityTransport) Redeem(context.Context, roomtransfer.RedeemRequest) (contracts.TunnelLease, error) {
	panic("unexpected lease")
}

type relayLink struct{}

func (relayLink) StorageProbeRelayAvailable() bool                          { return false }
func (relayLink) SetStorageProbeRelaySink(func(wcp.StorageProbeRelayEvent)) {}
func (relayLink) OpenStorageProbeRelay(string, contracts.StorageProbeRelayOpen, time.Time) string {
	return contracts.StorageProbeRelayWorkerUnavailable
}
func (relayLink) ForwardStorageProbeRelayData(contracts.StorageProbeRelayData)  {}
func (relayLink) CloseStorageProbeRelay(contracts.StorageProbeRelayClose, bool) {}

type exchangeHandler struct{}

func (exchangeHandler) HandleExchangeOffer(context.Context, []byte)       {}
func (exchangeHandler) HandleExchangeCancel(context.Context, []byte)      {}
func (exchangeHandler) HandleWorkspaceOffer(context.Context, []byte)      {}
func (exchangeHandler) HandleWorkspaceCancel(context.Context, []byte)     {}
func (exchangeHandler) SetRoomWorkloadReporter(runs.RoomWorkloadReporter) {}

type testPlanes struct {
	transfers *transfers.Plane
	rooms     *roomsplane.Plane
	media     *mediaplane.Plane
	runs      *runs.Plane
}

func (planes testPlanes) all() []session.Plane {
	return []session.Plane{planes.transfers, planes.rooms, planes.media, planes.runs}
}

func newPlanes(t *testing.T) testPlanes {
	t.Helper()
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator"}, workers, hybridCapabilityTransport{},
		dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	rooms, err := roomtransfer.NewService(roomtransfer.Config{}, tasks, roomtransfer.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := roomworkloads.OpenManager(t.TempDir(), tasks)
	if err != nil {
		t.Fatal(err)
	}
	transferPlane, err := transfers.New(tasks, relayLink{})
	if err != nil {
		t.Fatal(err)
	}
	media, err := mediaplane.New(manager)
	if err != nil {
		t.Fatal(err)
	}
	return testPlanes{transfers: transferPlane, rooms: roomsplane.New(rooms, manager), media: media,
		runs: runs.NewPlane(exchangeHandler{})}
}

func TestPlanesSubscribeTheRuntimeSubjectsInTheFamiliesOrder(t *testing.T) {
	connection := &sessiontest.FakeConn{}
	control := session.NewControl(session.NATSConfig{Environment: "dev", Hotkey: "5F3sa2TJAWMqDhXG6jhV4N8ko9SxwGy8TpaNS1repo5EYjQX",
		GatewayURL: "https://orchestrator.test", RequestTimeout: time.Second}, connection, newPlanes(t).all()...)
	closeSession, err := session.BindForTest(context.Background(), control)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	prefix := "beam.orch.control.v2.dev.runtime.5f3sa2tjawmqdhxg6jhv4n8ko9sxwgy8tpans1repo5eyjqx."
	var want []string
	for _, messageType := range []string{"task_offer_batch", "task_offer_batch_cancel", "room_task_offer_batch", "room_task_cancel",
		"room_lane_lease_update", "room_workload_offer", "room_workload_cancel", "media_topology_update", "media_cert_result",
		"storage_probe_relay_open", "storage_probe_relay_data", "storage_probe_relay_close"} {
		want = append(want, prefix+messageType)
	}
	if got := connection.Subjects(); !slices.Equal(got, want) {
		t.Fatalf("subscriptions\n got %v\nwant %v", got, want)
	}
}

func TestRoomWorkloadFamilyFollowsTheKind(t *testing.T) {
	control := session.NewControl(session.NATSConfig{Hotkey: "hotkey-1"}, nil, newPlanes(t).all()...)
	for kind, want := range map[domain.Kind]session.ControlFamily{
		runs.ExchangeSessionKind: session.FamilyRunExchange, runs.WorkspaceLegKind: session.FamilyRunExchange,
		domain.KindRoomMedia: session.FamilyMedia, domain.KindRoomStream: session.FamilyRoomWorkloads,
		domain.KindRoomMessage: session.FamilyRoomWorkloads, "": session.FamilyRoomWorkloads,
	} {
		for _, messageType := range []string{"room_workload_offer", "room_workload_cancel"} {
			encoded := sessiontest.Payload(t, map[string]any{"type": messageType, "kind": string(kind), "workload_id": "w-1"})
			if got, ok := session.RouteFamilyForTest(control, messageType, encoded); !ok || got != want {
				t.Fatalf("%s kind %q: family %s want %s", messageType, kind, got, want)
			}
		}
	}
	if got, ok := session.RouteFamilyForTest(control, "room_workload_offer", []byte("not msgpack")); !ok ||
		got != session.FamilyRoomWorkloads {
		t.Fatalf("unreadable payload: family %s", got)
	}

	alone := session.NewControl(session.NATSConfig{Hotkey: "hotkey-1"}, nil, runs.NewPlane(exchangeHandler{}))
	encoded := sessiontest.Payload(t, map[string]any{"type": "room_workload_offer", "kind": "room.stream", "workload_id": "w-1"})
	if family, ok := session.RouteFamilyForTest(alone, "room_workload_offer", encoded); ok {
		t.Fatalf("room.stream routed to %s without the rooms plane", family)
	}
}

func TestCapabilityManifestOfThePlanesWithoutWorkers(t *testing.T) {
	control := session.NewControl(session.NATSConfig{Hotkey: "hotkey-1"}, nil, newPlanes(t).all()...)
	manifest := control.CapabilityManifest(time.Now())
	if len(manifest.Capabilities) != 0 || manifest.Capacity.AvailableConnections != 0 {
		t.Fatalf("an orchestrator without Workers advertised %v (%+v)", manifest.Capabilities, manifest.Capacity)
	}
}

func TestFirstManifestAfterReconnectListsRoomTransfers(t *testing.T) {
	session.ShortenRetriesForTest(t)
	now := time.Now().UTC()
	workers, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := workers.Join(orchestratordomain.Membership{OrchestratorID: "orchestrator", WorkerID: "worker", NodeID: "node",
		Status: "active", JoinedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	capacity := domain.Resources{MemoryBytes: 1 << 30, BandwidthMbps: 100, Connections: 32, Streams: 32}
	if err := workers.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: "worker", NodeID: "node", Status: "active",
		Capabilities: []string{contracts.RoomTransferCapability, contracts.RoomTransferDirectCapability, contracts.RoomTransferE2EECapability},
		Total:        capacity, Available: capacity, ObservedAt: now}, now); err != nil {
		t.Fatal(err)
	}
	transport := hybridCapabilityTransport{}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orchestrator"}, workers, transport, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	rooms, err := roomtransfer.NewService(roomtransfer.Config{}, tasks, roomtransfer.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	rooms.RegisterProvisioner(transport)
	connector, err := session.NewBeamCoreConnector(session.NATSConfig{URL: "nats://127.0.0.1:1", Environment: "dev",
		Hotkey: "hotkey-1", GatewayURL: "http://gateway.test", RequestTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	transferPlane, err := transfers.New(tasks, nil)
	if err != nil {
		t.Fatal(err)
	}
	connector.AttachPlane(transferPlane)
	connector.AttachPlane(roomsplane.New(rooms, nil))
	refused := map[string]any{"type": "error", "reason": "orchestrator_not_registered"}
	var mu sync.Mutex
	var sessions []*session.FakeTransport
	healthy := make(chan *session.FakeTransport, 1)
	connector.SetDialForTest(func() (*session.FakeTransport, error) {
		mu.Lock()
		defer mu.Unlock()
		overrides := map[string]map[string]any{"heartbeat": refused}
		if len(sessions) >= 2 {
			overrides = nil
		}
		transport := session.NewFakeTransport(&sessiontest.FakeConn{Reply: sessiontest.Replies(overrides)})
		sessions = append(sessions, transport)
		if len(sessions) == 3 {
			healthy <- transport
		}
		return transport, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- connector.Run(ctx) }()
	select {
	case <-healthy:
	case <-time.After(5 * time.Second):
		t.Fatal("the session was not reopened")
	}
	cancel()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for index, transport := range sessions {
		var first []any
		for _, request := range transport.Connection().Requests() {
			if request.Payload["type"] == "capability_update" {
				first, _ = request.Payload["capabilities"].([]any)
				break
			}
		}
		if !slices.Contains(first, any(contracts.RoomTransferCapability)) || !slices.Contains(first, any(contracts.RoomTransferE2EECapability)) {
			t.Fatalf("session %d: first capability_update %v lacks the room transfer capabilities", index+1, first)
		}
	}
}

func TestLegacyRoomWorkloadSubmitIsRefusedWhileDetached(t *testing.T) {
	planes := newPlanes(t)
	connector, err := session.NewBeamCoreConnector(session.NATSConfig{URL: "nats://127.0.0.1:1", Hotkey: "hotkey-1",
		GatewayURL: "http://gateway.test", TaskSubject: "tasks", Stream: "TASKS", Durable: "orchestrator"})
	if err != nil {
		t.Fatal(err)
	}
	connector.AttachPlane(planes.rooms)
	connector.AttachPlane(planes.media)
	ctx := context.Background()
	submit := func(kind domain.Kind) error {
		return connector.HandleJetStreamForTest(ctx, []byte(`{"type":"room_workload_submit","schema_version":"room-workload/v1","kind":"`+
			string(kind)+`","workload_id":"w-1"}`))
	}
	detached := func(err error) bool { return err != nil && strings.Contains(err.Error(), "detached") }
	for _, test := range []struct {
		family session.ControlFamily
		kind   domain.Kind
	}{{session.FamilyRoomWorkloads, domain.KindRoomStream}, {session.FamilyMedia, domain.KindRoomMedia}} {
		if err := connector.DetachFamily(test.family); err != nil {
			t.Fatal(err)
		}
		if err := submit(test.kind); !detached(err) {
			t.Fatalf("%s submit while detached: %v", test.kind, err)
		}
		if err := connector.AttachFamily(test.family); err != nil {
			t.Fatal(err)
		}
		if err := submit(test.kind); detached(err) {
			t.Fatalf("%s submit refused once attached: %v", test.kind, err)
		}
	}
	if err := connector.DetachFamily(session.FamilyRoomWorkloads); err != nil {
		t.Fatal(err)
	}
	cancel := connector.HandleJetStreamForTest(ctx, []byte(`{"type":"room_workload_cancel","schema_version":"room-workload/v1","kind":"room.stream"}`))
	if detached(cancel) {
		t.Fatalf("a cancellation was refused while detached: %v", cancel)
	}
}
