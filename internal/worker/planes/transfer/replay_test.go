package transfer

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/node"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/storageprobe"
)

func loopbackStorage(t *testing.T) (net.Listener, chan net.Conn) {
	t.Helper()
	storage, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.Close() })
	accepted := make(chan net.Conn, 8)
	go func() {
		for {
			conn, err := storage.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	return storage, accepted
}

func relayService(t *testing.T, keys signer, storage net.Listener) *storageprobe.Service {
	t.Helper()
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
	return service
}

func TestADuplicateOpenLeavesTheLiveRelay(t *testing.T) {
	storage, accepted := loopbackStorage(t)
	keys := newSigner(t)
	face := node.NewTransferPlane(PlaneName)
	relayPlane(t, face, relayService(t, keys, storage))
	orchestrator := wcpEmitter{messages: make(chan string, 64)}
	link := face.Bind(testHotkey, orchestrator)
	defer link.CloseAll()
	open := keys.open(t)
	link.Open(open)
	if got := orchestrator.next(t); got != "opened "+open.RelayID {
		t.Fatalf("got %q", got)
	}
	conn := <-accepted
	defer conn.Close()
	link.Open(open)
	if got := orchestrator.next(t); got != "close "+open.RelayID+" "+contracts.StorageProbeRelayIntentReplayed {
		t.Fatalf("the replay: %q", got)
	}
	link.Close(contracts.StorageProbeRelayClose{RelayID: open.RelayID})
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("the storage host received bytes instead of the close")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("the Orchestrator's close never reached the plane: the relay leaked")
	}
}

func TestAReplayIsRefusedAcrossPlaneRestarts(t *testing.T) {
	storage, _ := loopbackStorage(t)
	keys := newSigner(t)
	face := node.NewTransferPlane(PlaneName)
	first, firstPlane := relayPlane(t, face, relayService(t, keys, storage))
	orchestrator := wcpEmitter{messages: make(chan string, 64)}
	link := face.Bind(testHotkey, orchestrator)
	defer link.CloseAll()
	open := keys.open(t)
	link.Open(open)
	if got := orchestrator.next(t); got != "opened "+open.RelayID {
		t.Fatalf("got %q", got)
	}
	_ = firstPlane.Close()
	<-first.Done()
	face.Detach(first)
	if got := orchestrator.next(t); got != "close "+open.RelayID+" "+contracts.StorageProbeRelayWorkerUnavailable {
		t.Fatalf("got %q", got)
	}
	relayPlane(t, face, relayService(t, keys, storage))
	link.Open(open)
	if got := orchestrator.next(t); got != "close "+open.RelayID+" "+contracts.StorageProbeRelayIntentReplayed {
		t.Fatalf("the replay after a restart: %q", got)
	}
	other := wcpEmitter{messages: make(chan string, 64)}
	otherLink := face.Bind(testHotkey, other)
	defer otherLink.CloseAll()
	otherLink.Open(open)
	if got := other.next(t); got != "close "+open.RelayID+" "+contracts.StorageProbeRelayIntentReplayed {
		t.Fatalf("the replay on another WCP session: %q", got)
	}
	fresh := keys.open(t)
	link.Open(fresh)
	if got := orchestrator.next(t); got != "opened "+fresh.RelayID {
		t.Fatalf("a fresh intent: %q", got)
	}
}
