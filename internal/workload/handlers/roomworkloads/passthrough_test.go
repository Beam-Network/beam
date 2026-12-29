package roomworkloads

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"
)

func clientHello(t *testing.T, serverName string) []byte {
	t.Helper()
	client, server := net.Pipe()
	go func() {
		_ = tls.Client(client, &tls.Config{ServerName: serverName, InsecureSkipVerify: true}).Handshake()
	}()
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	header := make([]byte, 5)
	if _, err := io.ReadFull(server, header); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, int(header[3])<<8|int(header[4]))
	if _, err := io.ReadFull(server, body); err != nil {
		t.Fatal(err)
	}
	_ = server.Close()
	_ = client.Close()
	return append(header, body...)
}

func TestPeekServerNameReadsTheClientHello(t *testing.T) {
	for _, check := range []struct{ name, want string }{
		{"0123456789abcdef0123456789abcdef.0123456789abcdef0123456789abcdef.room-worker.invalid",
			"0123456789abcdef0123456789abcdef.0123456789abcdef0123456789abcdef.room-worker.invalid"},
		{"Worker.Example", "worker.example"},
		{"203.0.113.7", ""},
	} {
		hello := clientHello(t, check.name)
		client, server := net.Pipe()
		go func() {
			_, _ = client.Write(append(append([]byte{}, hello...), "after"...))
		}()
		got, peeked, err := peekServerName(server)
		if err != nil || got != check.want || !bytes.Equal(peeked, hello) {
			t.Fatalf("%s: name %q (%v), %d of %d bytes peeked", check.name, got, err, len(peeked), len(hello))
		}
		rest := make([]byte, 5)
		if _, err := io.ReadFull(server, rest); err != nil || string(rest) != "after" {
			t.Fatalf("%s: the bytes after the ClientHello: %q (%v)", check.name, rest, err)
		}
		_ = client.Close()
		_ = server.Close()
	}
}

func TestPeekServerNameLeavesOtherBytesAlone(t *testing.T) {
	client, server := net.Pipe()
	go func() { _, _ = client.Write([]byte("GET / HTTP/1.1\r\n\r\n")) }()
	name, peeked, err := peekServerName(server)
	if err != nil || name != "" || string(peeked) != "GET /" {
		t.Fatalf("plain bytes: name %q, peeked %q (%v)", name, peeked, err)
	}
	for _, malformed := range [][]byte{{1, 0, 0, 200, 3, 3}, {2, 0, 0, 0}, {}, {1, 0, 0, 2, 3, 3}} {
		if name := clientHelloServerName(malformed); name != "" {
			t.Fatalf("malformed %v named %q", malformed, name)
		}
	}

	hello := clientHello(t, "worker.example")
	for cut := 5; cut < len(hello); cut += 7 {
		_ = clientHelloServerName(hello[5:cut])
	}
}

func TestPassthroughListenerRoutesByServerName(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	routed := make(chan []byte, 1)
	listener := newPassthroughListener(raw, func(name string) PassthroughHandler {
		if name != "relayed.example" {
			return nil
		}
		return func(conn net.Conn, peeked []byte) {
			routed <- peeked
			_ = conn.Close()
		}
	})
	defer listener.Close()
	send := func(hello []byte) {
		conn, err := net.Dial("tcp", raw.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Write(hello)
		t.Cleanup(func() { _ = conn.Close() })
	}
	relayed := clientHello(t, "relayed.example")
	send(relayed)
	select {
	case peeked := <-routed:
		if !bytes.Equal(peeked, relayed) {
			t.Fatal("the handler did not get the ClientHello's bytes")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a registered name was not routed")
	}
	own := clientHello(t, "own.example")
	send(own)
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	replayed := make([]byte, len(own))
	_ = accepted.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(accepted, replayed); err != nil || !bytes.Equal(replayed, own) {
		t.Fatalf("the own TLS got %d bytes (%v)", len(replayed), err)
	}
	_ = accepted.Close()
}

func TestPassthroughRegistrationsFallBack(t *testing.T) {
	server := NewDirectServer(DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
	var hits []string
	handler := func(label string) PassthroughHandler {
		return func(net.Conn, []byte) { hits = append(hits, label) }
	}
	route := func() string {
		handler := server.passthroughFor("relayed.example")
		if handler == nil {
			return ""
		}
		hits = nil
		handler(nil, nil)
		return hits[0]
	}
	releaseOld, ok := server.RegisterPassthrough("Relayed.Example", handler("old"))
	if !ok {
		t.Fatal("refused")
	}
	releaseNew, _ := server.RegisterPassthrough("relayed.example", handler("new"))
	if got := route(); got != "new" {
		t.Fatalf("routed to %q, want the latest", got)
	}
	releaseNew()
	if got := route(); got != "old" {
		t.Fatalf("after the latest ended: %q", got)
	}
	releaseNew2, _ := server.RegisterPassthrough("relayed.example", handler("new"))
	releaseOld()
	if got := route(); got != "new" {
		t.Fatalf("after the older ended: %q", got)
	}
	releaseNew2()
	if server.passthroughFor("relayed.example") != nil {
		t.Fatal("a name nobody holds is still routed")
	}
}
