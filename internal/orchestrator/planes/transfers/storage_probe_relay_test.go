package transfers

import (
	"encoding/base64"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

const (
	relayVectorHotkey  = "5F3sa2TJAWMqDhXG6jhV4N8ko9SxwGy8TpaNS1repo5EYjQX"
	relayVectorRelayID = "6f1c2a4e-8b3d-4c5e-9f60-7a8b9c0d1e2f"
	relayVectorKey     = "A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg"
	relayVectorSig     = "XpeeggB4jEPxb7r5qD1zQthVOBhRZxTQPBgHN9K1qL-ztwV3R_GcugRotH8knlcWuu0fvH2dTsqE3E16nddoDw"
)

func relayVectorIntent() map[string]any {
	return map[string]any{
		"schema_version": "storage-probe-relay/v2", "key_id": "56475aa75463474c", "environment": "dev",
		"relay_id": relayVectorRelayID, "orchestrator_hotkey": relayVectorHotkey, "worker_id": "worker-7d1f",
		"host": "example-bucket.s3.us-east-1.amazonaws.com", "port": 443,
		"issued_at": "2026-10-01T12:00:00.000Z", "expires_at": "2026-10-01T12:00:45.000Z",
		"max_bytes_up": 65536, "max_bytes_down": 65536, "max_frame_bytes": 16384, "nonce": "AAECAwQFBgcICQoLDA0ODw",
	}
}

var relayVectorNow = time.Date(2026, 10, 1, 12, 0, 10, 0, time.UTC)

type fakeRelayOpen struct {
	workerID  string
	open      contracts.StorageProbeRelayOpen
	expiresAt time.Time
}

type fakeRelayClose struct {
	request contracts.StorageProbeRelayClose
	notify  bool
}

type fakeRelayLink struct {
	mu         sync.Mutex
	available  bool
	openReason string
	sink       func(wcp.StorageProbeRelayEvent)
	opens      []fakeRelayOpen
	data       []contracts.StorageProbeRelayData
	closes     []fakeRelayClose
}

func (link *fakeRelayLink) StorageProbeRelayAvailable() bool {
	link.mu.Lock()
	defer link.mu.Unlock()
	return link.available
}

func (link *fakeRelayLink) SetStorageProbeRelaySink(sink func(wcp.StorageProbeRelayEvent)) {
	link.mu.Lock()
	defer link.mu.Unlock()
	link.sink = sink
}

func (link *fakeRelayLink) OpenStorageProbeRelay(workerID string, open contracts.StorageProbeRelayOpen, expiresAt time.Time) string {
	link.mu.Lock()
	defer link.mu.Unlock()
	link.opens = append(link.opens, fakeRelayOpen{workerID: workerID, open: open, expiresAt: expiresAt})
	return link.openReason
}

func (link *fakeRelayLink) ForwardStorageProbeRelayData(frame contracts.StorageProbeRelayData) {
	link.mu.Lock()
	defer link.mu.Unlock()
	link.data = append(link.data, frame)
}

func (link *fakeRelayLink) CloseStorageProbeRelay(request contracts.StorageProbeRelayClose, notify bool) {
	link.mu.Lock()
	defer link.mu.Unlock()
	link.closes = append(link.closes, fakeRelayClose{request: request, notify: notify})
}

func newRelayControl(t *testing.T, link *fakeRelayLink) (testControl, *sessiontest.FakeConn) {
	t.Helper()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: "orch-1", CreatedAt: relayVectorNow})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch-1"}, orchestratorRegistry, fakeWCPControl{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	connection := &sessiontest.FakeConn{}
	control := newTestControl(t, NATSConfig{Environment: "dev", Hotkey: relayVectorHotkey, GatewayURL: "https://orchestrator.test",
		RequestTimeout: time.Second}, connection, tasks, link)
	return control, connection
}

func TestStorageProbeRelayCapabilityFollowsConnectedWorkers(t *testing.T) {
	link := &fakeRelayLink{}
	control, _ := newRelayControl(t, link)
	if contracts.AdvertisesCapabilityProtocol(control.capabilityManifest(relayVectorNow), contracts.StorageProbeRelayCapability) {
		t.Fatal("relay capability advertised without a relay-capable worker")
	}
	link.available = true
	manifest := control.capabilityManifest(relayVectorNow)
	if !contracts.AdvertisesCapabilityProtocol(manifest, contracts.StorageProbeRelayCapability) {
		t.Fatalf("relay capability missing: %+v", manifest)
	}
	found := false
	for _, protocol := range manifest.Protocols {
		if protocol.Name == "storage.probe.relay.v2" {
			found = protocol.Min == 2 && protocol.Max == 2
		}
	}
	for _, capability := range manifest.Capabilities {
		if capability == "storage.probe.relay.v1" {
			t.Fatalf("relay must not advertise v1: %+v", manifest)
		}
	}
	if !found || manifest.Capacity.AvailableConnections != 0 {
		t.Fatalf("relay must advertise protocol v2 without adding room capacity: %+v", manifest)
	}
}

func TestStorageProbeRelayOpenForwardsTheSignedIntentUnchanged(t *testing.T) {
	literalIntent := relayVectorIntent()
	literalIntent["host"], literalIntent["port"] = "2606:4700:4700::1111", 9443
	for _, vector := range []struct {
		name      string
		intent    map[string]any
		signature string
		host      string
		port      int64
	}{
		{name: "hostname", intent: relayVectorIntent(), signature: relayVectorSig,
			host: "example-bucket.s3.us-east-1.amazonaws.com", port: 443},
		{name: "IP literal on a non-443 port", intent: literalIntent,
			signature: "0y9syYovFinfeXrKvYGcspgWzKzEWXN2ojnOTNYbPYXp4QFeWikyCkvTX9nqfdiUdFv2BoJNeokLuPduauNtDA",
			host:      "2606:4700:4700::1111", port: 9443},
	} {
		t.Run(vector.name, func(t *testing.T) {
			link := &fakeRelayLink{}
			control, connection := newRelayControl(t, link)
			payload := beamCorePayload(t, map[string]any{"type": "storage_probe_relay_open", "relay_id": relayVectorRelayID,
				"intent": vector.intent, "signature": vector.signature})
			if err := control.handleStorageProbeRelayMessage("storage_probe_relay_open", payload, relayVectorNow); err != nil {
				t.Fatal(err)
			}
			if len(link.opens) != 1 || len(connection.Published()) != 0 {
				t.Fatalf("opens=%+v published=%+v", link.opens, connection.Published())
			}
			forwarded := link.opens[0]
			if forwarded.workerID != "worker-7d1f" || forwarded.open.RelayID != relayVectorRelayID || forwarded.open.Signature != vector.signature ||
				!forwarded.expiresAt.Equal(time.Date(2026, 10, 1, 12, 0, 45, 0, time.UTC)) {
				t.Fatalf("unexpected forwarded open: %+v", forwarded)
			}
			intent, err := contracts.ParseStorageProbeRelayIntent(forwarded.open.Intent)
			if err != nil {
				t.Fatal(err)
			}
			if intent.Host != vector.host || intent.Port != vector.port || intent.ValidateFields() != nil {
				t.Fatalf("forwarded intent target %s:%d, want %s:%d", intent.Host, intent.Port, vector.host, vector.port)
			}
			key, err := contracts.ParseStorageProbeRelayPublicKey(relayVectorKey)
			if err != nil {
				t.Fatal(err)
			}
			if !contracts.VerifyStorageProbeRelayIntent(key, intent, forwarded.open.Signature) {
				t.Fatal("forwarded intent no longer verifies: values changed in transit")
			}
		})
	}
}

func TestStorageProbeRelayOpenRefusalsArePublishedAsCloses(t *testing.T) {
	tests := []struct {
		name       string
		payload    func() map[string]any
		now        time.Time
		linkReason string
		reason     string
		linkCalled bool
	}{
		{name: "worker unavailable", now: relayVectorNow, linkReason: contracts.StorageProbeRelayWorkerUnavailable,
			reason: contracts.StorageProbeRelayWorkerUnavailable, linkCalled: true},
		{name: "relay unsupported", now: relayVectorNow, linkReason: contracts.StorageProbeRelayUnsupported,
			reason: contracts.StorageProbeRelayUnsupported, linkCalled: true},
		{name: "expired", now: relayVectorNow.Add(time.Minute), reason: contracts.StorageProbeRelayIntentExpired},
		{name: "unknown open field", now: relayVectorNow, reason: contracts.StorageProbeRelayIntentInvalid,
			payload: func() map[string]any {
				return map[string]any{"type": "storage_probe_relay_open", "relay_id": relayVectorRelayID,
					"intent": relayVectorIntent(), "signature": relayVectorSig, "extra": true}
			}},
		{name: "unknown intent field", now: relayVectorNow, reason: contracts.StorageProbeRelayIntentInvalid,
			payload: func() map[string]any {
				intent := relayVectorIntent()
				intent["extra"] = "x"
				return map[string]any{"type": "storage_probe_relay_open", "relay_id": relayVectorRelayID,
					"intent": intent, "signature": relayVectorSig}
			}},
		{name: "relay id mismatch", now: relayVectorNow, reason: contracts.StorageProbeRelayIntentInvalid,
			payload: func() map[string]any {
				intent := relayVectorIntent()
				intent["relay_id"] = "00000000-0000-4000-8000-000000000000"
				return map[string]any{"type": "storage_probe_relay_open", "relay_id": relayVectorRelayID,
					"intent": intent, "signature": relayVectorSig}
			}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			link := &fakeRelayLink{openReason: test.linkReason}
			control, connection := newRelayControl(t, link)
			payload := map[string]any{"type": "storage_probe_relay_open", "relay_id": relayVectorRelayID,
				"intent": relayVectorIntent(), "signature": relayVectorSig}
			if test.payload != nil {
				payload = test.payload()
			}
			if err := control.handleStorageProbeRelayMessage("storage_probe_relay_open", beamCorePayload(t, payload), test.now); err != nil {
				t.Fatal(err)
			}
			if (len(link.opens) == 1) != test.linkCalled {
				t.Fatalf("link opens=%d, want called=%t", len(link.opens), test.linkCalled)
			}
			published := connection.Published()
			if len(published) != 1 {
				t.Fatalf("published=%+v", published)
			}
			want := "beam.orch.control.v2.dev.orch.5f3sa2tjawmqdhxg6jhv4n8ko9sxwgy8tpans1repo5eyjqx.storage_probe_relay_close"
			message := published[0]
			if message.Subject != want || len(message.Payload) != 3 || message.Payload["type"] != "storage_probe_relay_close" ||
				message.Payload["relay_id"] != relayVectorRelayID || message.Payload["reason"] != test.reason {
				t.Fatalf("unexpected close: %+v", message)
			}
		})
	}
}

func TestStorageProbeRelayFramesAndClosesFromBeamCore(t *testing.T) {
	link := &fakeRelayLink{}
	control, connection := newRelayControl(t, link)
	data := base64.StdEncoding.EncodeToString([]byte("tls-record"))
	frame := beamCorePayload(t, map[string]any{"type": "storage_probe_relay_data", "relay_id": relayVectorRelayID, "seq": 3, "data": data})
	if err := control.handleStorageProbeRelayMessage("storage_probe_relay_data", frame, relayVectorNow); err != nil {
		t.Fatal(err)
	}
	if len(link.data) != 1 || link.data[0] != (contracts.StorageProbeRelayData{RelayID: relayVectorRelayID, Seq: 3, Data: data}) {
		t.Fatalf("forwarded data=%+v", link.data)
	}
	malformed := beamCorePayload(t, map[string]any{"type": "storage_probe_relay_data", "relay_id": relayVectorRelayID,
		"seq": 4, "data": data, "extra": 1})
	if err := control.handleStorageProbeRelayMessage("storage_probe_relay_data", malformed, relayVectorNow); err == nil {
		t.Fatal("malformed frame was accepted")
	}
	closeFrame := beamCorePayload(t, map[string]any{"type": "storage_probe_relay_close", "relay_id": relayVectorRelayID, "reason": "completed"})
	if err := control.handleStorageProbeRelayMessage("storage_probe_relay_close", closeFrame, relayVectorNow); err != nil {
		t.Fatal(err)
	}
	if len(link.closes) != 2 ||
		link.closes[0] != (fakeRelayClose{request: contracts.StorageProbeRelayClose{RelayID: relayVectorRelayID, Reason: "protocol_error"}, notify: true}) ||
		link.closes[1] != (fakeRelayClose{request: contracts.StorageProbeRelayClose{RelayID: relayVectorRelayID, Reason: "completed"}, notify: false}) {
		t.Fatalf("closes=%+v", link.closes)
	}
	mistyped := beamCorePayload(t, map[string]any{"type": "storage_probe_relay_close", "relay_id": relayVectorRelayID, "seq": 0, "data": data})
	if err := control.handleStorageProbeRelayMessage("storage_probe_relay_data", mistyped, relayVectorNow); err == nil {
		t.Fatal("payload whose type differs from its subject was accepted")
	}
	if len(connection.Published()) != 0 {
		t.Fatalf("frames from BeamCore must not be answered: %+v", connection.Published())
	}
}

func TestStorageProbeRelayEventsArePublishedWithoutReply(t *testing.T) {
	control, connection := newRelayControl(t, &fakeRelayLink{})
	control.publishStorageProbeRelayEvent(wcp.StorageProbeRelayEvent{Type: contracts.StorageProbeRelayOpenedType, RelayID: relayVectorRelayID})
	control.publishStorageProbeRelayEvent(wcp.StorageProbeRelayEvent{Type: contracts.StorageProbeRelayDataType, RelayID: relayVectorRelayID,
		Seq: 7, Data: "AQID"})
	published := connection.Published()
	if len(published) != 2 || len(connection.Requests()) != 0 {
		t.Fatalf("published=%+v requests=%+v", published, connection.Requests())
	}
	prefix := "beam.orch.control.v2.dev.orch.5f3sa2tjawmqdhxg6jhv4n8ko9sxwgy8tpans1repo5eyjqx."
	if published[0].Subject != prefix+"storage_probe_relay_opened" || len(published[0].Payload) != 2 {
		t.Fatalf("unexpected opened: %+v", published[0])
	}
	seq, ok := msgpackInteger(published[1].Payload["seq"])
	if published[1].Subject != prefix+"storage_probe_relay_data" || !ok || seq != 7 || published[1].Payload["data"] != "AQID" {
		t.Fatalf("unexpected data frame: %+v", published[1])
	}
	if _, isFloat := published[1].Payload["seq"].(float64); isFloat {
		t.Fatal("seq must be encoded as a MessagePack integer")
	}
	encoded, _ := json.Marshal(published[1].Payload)
	if len(published[1].Payload) != 4 {
		t.Fatalf("data frame has extra fields: %s", encoded)
	}
}

func TestDetachedRelayOpenIsClosedWorkerUnavailable(t *testing.T) {
	link := &fakeRelayLink{available: true}
	control, connection := newRelayControl(t, link)
	var refuse func([]byte)
	for _, route := range control.Routes() {
		if route.Type == contracts.StorageProbeRelayOpenType {
			refuse = route.Refuse
		}
	}
	if refuse == nil {
		t.Fatal("the relay open route has no refusal")
	}
	refuse(beamCorePayload(t, map[string]any{"type": contracts.StorageProbeRelayOpenType, "relay_id": relayVectorRelayID,
		"intent": relayVectorIntent(), "signature": relayVectorSig}))
	published := connection.Published()
	if len(published) != 1 || published[0].Payload["type"] != contracts.StorageProbeRelayCloseType ||
		published[0].Payload["relay_id"] != relayVectorRelayID ||
		published[0].Payload["reason"] != contracts.StorageProbeRelayWorkerUnavailable {
		t.Fatalf("detached relay open answered %+v, want a close with worker_unavailable", published)
	}
	if len(link.opens) != 0 {
		t.Fatal("a detached relay open reached the Workers")
	}
}
