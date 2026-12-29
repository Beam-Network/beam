package seat

import (
	"bufio"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type sharedAcceptTransport struct {
	mu      sync.Mutex
	waiters []chan *circuit.Conn
}

func (t *sharedAcceptTransport) Dial(context.Context, string, string, circuit.OpenRequest) (*circuit.Conn, error) {
	return nil, net.ErrClosed
}

func (t *sharedAcceptTransport) AcceptFor(ctx context.Context, _, _ string) (*circuit.Conn, error) {
	ready := make(chan *circuit.Conn, 1)
	t.mu.Lock()
	t.waiters = append(t.waiters, ready)
	t.mu.Unlock()
	select {
	case connection := <-ready:
		return connection, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *sharedAcceptTransport) waiting() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.waiters)
}

func (t *sharedAcceptTransport) deliver(connection *circuit.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ready := t.waiters[0]
	t.waiters = t.waiters[1:]
	ready <- connection
}

func TestComputePlaneSeatsShareExchangeStreams(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	transport := &sharedAcceptTransport{}
	waitWaiters := func(count int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for transport.waiting() < count {
			if time.Now().After(deadline) {
				t.Fatalf("%d accept loop(s) waiting, want %d", transport.waiting(), count)
			}
			time.Sleep(time.Millisecond)
		}
	}

	handler, err := NewSeatHandler(SeatConfig{Config: computehost.Config{ScratchRoot: t.TempDir()},
		Transport: func() ExchangeTransport { return transport }})
	if err != nil {
		t.Fatal(err)
	}
	seatA, seatB := exchangeTestSeat(t, "att_a"), exchangeTestSeat(t, "att_b")
	handler.exchange.attach(ctx, transport, seatA)
	waitWaiters(1)
	handler.exchange.attach(ctx, transport, seatB)

	time.Sleep(20 * time.Millisecond)
	if waiting := transport.waiting(); waiting != 1 {
		t.Fatalf("%d accept loops for one circuit, want 1", waiting)
	}
	digestA := holdTestArtifact(t, seatA, []byte("state of seat a"))
	digestB := holdTestArtifact(t, seatB, []byte("state of seat b"))

	get := func(attempt, digest string) runseat.ExchangeHeader {
		t.Helper()
		waitWaiters(1)
		local, remote := net.Pipe()
		defer local.Close()
		transport.deliver(&circuit.Conn{Conn: remote, CircuitID: "circuit_x", Protocol: runseat.ExchangeProtocol,
			Metadata: map[string]string{exchangeOperation: runseat.ExchangeGet, exchangeSHA256: digest,
				exchangeAttempt: attempt, exchangeRun: "drun_x", exchangeFromSeat: "seat_reader"}})
		_ = local.SetDeadline(time.Now().Add(5 * time.Second))
		reader := bufio.NewReader(local)
		header, err := readExchangeHeader(reader)
		if err != nil {
			t.Fatal(err)
		}
		if header.OK {
			_, _ = io.CopyN(io.Discard, reader, header.SizeBytes)
		}
		return header
	}

	if header := get("att_b", digestB); !header.OK || header.SizeBytes != int64(len("state of seat b")) {
		t.Fatalf("the stream for seat B: %+v", header)
	}
	if header := get("att_a", digestA); !header.OK || header.SizeBytes != int64(len("state of seat a")) {
		t.Fatalf("the stream for seat A: %+v", header)
	}
	if handler.exchange.local("att_b") != seatB || handler.exchange.local("att_a") != seatA {
		t.Fatal("the seats of one plane process see each other as local")
	}
}
