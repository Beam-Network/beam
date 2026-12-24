package sfu

import (
	"bytes"
	"net"
	"testing"
	"time"
)

func listenLoopback(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func receive(conn *net.UDPConn, count int, timeout time.Duration) map[string]bool {
	got := map[string]bool{}
	buf := make([]byte, 4*sendBufferSize)
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	for len(got) < count {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		got[string(buf[:n])] = true
	}
	return got
}

func batchSocket(t *testing.T) *batchConn {
	t.Helper()
	socket, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	conn := newBatchConn(socket)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestBatchConnSendsHeldDatagramsAtRelease(t *testing.T) {
	receiver := listenLoopback(t)
	conn := batchSocket(t)
	var want [][]byte
	for index := range 3 * sendBatchMax {
		datagram := bytes.Repeat([]byte{byte(index)}, 10+index)
		if index == 2*sendBatchMax {
			datagram = bytes.Repeat([]byte{0xab}, sendBufferSize+500)
		}
		want = append(want, datagram)
	}
	received := make(chan map[string]bool, 1)
	go func() { received <- receive(receiver, len(want), 5*time.Second) }()
	refused := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	conn.hold()
	for index, datagram := range want {
		if index == sendBatchMax+5 {
			if _, err := conn.WriteTo([]byte("port zero"), refused); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := conn.WriteTo(datagram, receiver.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	conn.mu.Lock()
	queued := len(conn.queue)
	conn.mu.Unlock()
	if queued != len(want) {
		t.Fatalf("%d datagrams queued while held, want %d", queued, len(want))
	}
	conn.release()
	got := <-received
	for index, datagram := range want {
		if !got[string(datagram)] {
			t.Fatalf("datagram %d (%d bytes) not received; %d of %d were", index, len(datagram), len(got), len(want))
		}
	}
}

func TestBatchConnSendsUnheldAndFullQueues(t *testing.T) {
	receiver := listenLoopback(t)
	conn := batchSocket(t)
	if _, err := conn.WriteTo([]byte("now"), receiver.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	if got := receive(receiver, 1, 5*time.Second); !got["now"] {
		t.Fatal("an unheld datagram was not sent at once")
	}
	sink := listenLoopback(t)
	conn.hold()
	defer conn.release()
	for range sendQueueMax + 10 {
		if _, err := conn.WriteTo([]byte{1}, sink.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	conn.mu.Lock()
	queued := len(conn.queue)
	conn.mu.Unlock()
	if queued != 10 {
		t.Fatalf("%d datagrams queued, want the 10 written after the queue was sent", queued)
	}
}
