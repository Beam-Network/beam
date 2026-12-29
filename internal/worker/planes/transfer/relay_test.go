package transfer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/storageprobe"
)

const (
	testHotkey   = "5F3sa2TJAWMqDhXG6jhV4N8ko9SxwGy8TpaNS1repo5EYjQX"
	testWorkerID = "worker-7d1f"
)

type wcpEmitter struct{ messages chan string }

func (e wcpEmitter) Opened(value contracts.StorageProbeRelayOpened) error {
	e.messages <- "opened " + value.RelayID
	return nil
}
func (e wcpEmitter) Data(value contracts.StorageProbeRelayData) error {
	data, _ := base64.StdEncoding.DecodeString(value.Data)
	e.messages <- "data " + string(data)
	return nil
}
func (e wcpEmitter) Close(value contracts.StorageProbeRelayClose) error {
	e.messages <- "close " + value.RelayID + " " + value.Reason
	return nil
}

func (e wcpEmitter) next(t *testing.T) string {
	t.Helper()
	select {
	case message := <-e.messages:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("nothing reached the Orchestrator")
		return ""
	}
}

type signer struct {
	privateKey ed25519.PrivateKey
	publicKey  string
	keyID      string
}

func newSigner(t *testing.T) signer {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{privateKey: privateKey, publicKey: base64.RawURLEncoding.EncodeToString(publicKey),
		keyID: contracts.StorageProbeRelayKeyID(publicKey)}
}

func (s signer) open(t *testing.T) contracts.StorageProbeRelayOpen {
	t.Helper()
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	id := hex.EncodeToString(random[:16])
	now := time.Now()
	intent := contracts.StorageProbeRelayIntent{SchemaVersion: contracts.StorageProbeRelayIntentSchema, KeyID: s.keyID,
		Environment: "dev", RelayID: id[0:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:32],
		OrchestratorHotkey: testHotkey, WorkerID: testWorkerID, Host: "storage.example.com", Port: 443,
		IssuedAt: now.UTC().Format("2006-01-02T15:04:05.000Z"), ExpiresAt: now.Add(30 * time.Second).UTC().Format("2006-01-02T15:04:05.000Z"),
		MaxBytesUp: contracts.StorageProbeRelayMaxBytes, MaxBytesDown: contracts.StorageProbeRelayMaxBytes,
		MaxFrameBytes: contracts.StorageProbeRelayMaxFrameBytes, Nonce: base64.RawURLEncoding.EncodeToString(random[16:])}
	raw, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	signature := base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.privateKey, intent.CanonicalMessage()))
	return contracts.StorageProbeRelayOpen{RelayID: intent.RelayID, Intent: raw, Signature: signature}
}

func relayPlane(t *testing.T, face *node.TransferPlane, service *storageprobe.Service) (*planeapi.Session, *planeapi.Conn) {
	t.Helper()
	listener, err := planeapi.Listen(t.TempDir(), PlaneName)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	planeSide := make(chan *planeapi.Conn, 1)
	go func() {
		conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: PlaneName, Secret: listener.Secret()})
		if err != nil {
			close(planeSide)
			return
		}
		planeSide <- conn
		relays := newRelayServer(service)
		defer relays.closeAll()
		_ = planeapi.Serve(ctx, conn, planeapi.Plane{Relay: relays.handle})
	}()
	conn, _, err := listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session := planeapi.NewSession(conn, PlaneName, face.Hooks())
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	<-session.Ready()
	face.Attach(session)
	return session, <-planeSide
}

func TestStorageProbeRelayOverThePlaneAPI(t *testing.T) {
	storage, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer storage.Close()
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			conn, err := storage.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	keys := newSigner(t)
	service, err := storageprobe.New(storageprobe.Config{Environment: "dev", WorkerID: testWorkerID, PublicKeys: []string{keys.publicKey},
		Resolve: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("52.216.0.10")}, nil
		},
		Dial: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", storage.Addr().String())
		}})
	if err != nil {
		t.Fatal(err)
	}
	face := node.NewTransferPlane(PlaneName)
	first, firstPlane := relayPlane(t, face, service)
	orchestrator := wcpEmitter{messages: make(chan string, 64)}
	link := face.Bind(testHotkey, orchestrator)
	defer link.CloseAll()

	open := keys.open(t)
	link.Open(open)
	if got := orchestrator.next(t); got != "opened "+open.RelayID {
		t.Fatalf("got %q", got)
	}
	var storageConn net.Conn
	select {
	case storageConn = <-accepted:
		defer storageConn.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("the plane did not dial the storage host")
	}
	link.Data(contracts.StorageProbeRelayData{RelayID: open.RelayID, Seq: 0, Data: base64.StdEncoding.EncodeToString([]byte("hello"))})
	up := make([]byte, 5)
	_ = storageConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(storageConn, up); err != nil || string(up) != "hello" {
		t.Fatalf("upstream %q, %v", up, err)
	}
	if _, err := storageConn.Write([]byte("world")); err != nil {
		t.Fatal(err)
	}
	if got := orchestrator.next(t); got != "data world" {
		t.Fatalf("got %q", got)
	}

	_ = firstPlane.Close()
	<-first.Done()
	face.Detach(first)
	if got := orchestrator.next(t); got != "close "+open.RelayID+" "+contracts.StorageProbeRelayWorkerUnavailable {
		t.Fatalf("got %q", got)
	}
	refused := keys.open(t)
	link.Open(refused)
	if got := orchestrator.next(t); got != "close "+refused.RelayID+" "+contracts.StorageProbeRelayWorkerUnavailable {
		t.Fatalf("an open without a plane: %q", got)
	}

	relayPlane(t, face, service)
	again := keys.open(t)
	link.Open(again)
	if got := orchestrator.next(t); got != "opened "+again.RelayID {
		t.Fatalf("after the restart: %q", got)
	}
	link.Close(contracts.StorageProbeRelayClose{RelayID: again.RelayID})
	select {
	case got := <-orchestrator.messages:
		t.Fatalf("a frame after the Orchestrator's close: %q", got)
	case <-time.After(150 * time.Millisecond):
	}
}
