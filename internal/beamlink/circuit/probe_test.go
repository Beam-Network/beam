package circuit

import (
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestProbeEndpointVerifiesTheWorkerNodeKey(t *testing.T) {
	identity, key := testIdentity(t, "worker-a")
	table, err := OpenTable(filepath.Join(t.TempDir(), "a.json"), identity)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(identity, key, table)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	endpoint, err := service.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	if err := ProbeEndpoint(ctx, endpoint, identity.NodeID, nil); err != nil {
		t.Fatalf("a reachable Worker's endpoint failed the probe: %v", err)
	}
	other, _ := testIdentity(t, "worker-b")
	if err := ProbeEndpoint(ctx, endpoint, other.NodeID, nil); err == nil {
		t.Fatal("an endpoint served by another node key passed the probe")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()
	if err := ProbeEndpoint(ctx, closed, identity.NodeID, nil); err == nil {
		t.Fatal("an endpoint nobody listens on passed the probe")
	}
	if err := ProbeEndpoint(ctx, "", identity.NodeID, nil); err == nil {
		t.Fatal("a probe without an endpoint passed")
	}

	if err := ProbeEndpoint(ctx, endpoint, identity.NodeID, RefuseLocalAddress); err == nil {
		t.Fatal("a loopback endpoint was probed under RefuseLocalAddress")
	}
}

func TestRefuseLocalAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "::1", "169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1", "::ffff:127.0.0.1"} {
		if RefuseLocalAddress(netip.MustParseAddr(address).Unmap()) == nil {
			t.Errorf("%s allowed", address)
		}
	}
	for _, address := range []string{"203.0.113.10", "10.0.0.5", "192.168.1.20", "2001:db8::1"} {
		if err := RefuseLocalAddress(netip.MustParseAddr(address)); err != nil {
			t.Errorf("%s refused: %v", address, err)
		}
	}
}
