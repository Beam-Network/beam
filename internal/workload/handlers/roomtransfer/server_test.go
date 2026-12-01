package roomtransfer

import (
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestRequestsRefusedBeforeAuthenticationEndTheirConnectionAtOnce(t *testing.T) {
	handler := NewHandler(Config{ListenAddress: "127.0.0.1:0"})
	shared, err := handler.sharedServer(false)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()
	if err := shared.add("transfer-1-lane-1-2", &session{token: "lane-token"}); err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct{ path, status string }{
		{"/invalid", "404"},
		{"/v1/room-transfers/another-lane/source/chunks/0", "404"},
		{"/v1/room-transfers/transfer-1-lane-1-2/source/chunks/0", "401"},
	} {
		conn, err := net.Dial("tcp", shared.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: worker\r\nAuthorization: Bearer another-token\r\nContent-Length: 1024\r\n\r\n", request.path)
		answer, err := io.ReadAll(conn)
		_ = conn.Close()
		if err != nil {
			t.Fatalf("%s: the connection must end with the answer, without the unsent body: %v", request.path, err)
		}
		if !strings.HasPrefix(string(answer), "HTTP/1.1 "+request.status+" ") {
			t.Fatalf("%s: want %s, got %q", request.path, request.status, answer)
		}
	}
}
