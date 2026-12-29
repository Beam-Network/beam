package seat

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type queuedTransport struct {
	streams chan *circuit.Conn
}

func (q queuedTransport) Dial(context.Context, string, string, circuit.OpenRequest) (*circuit.Conn, error) {
	return nil, net.ErrClosed
}

func (q queuedTransport) AcceptFor(ctx context.Context, _, _ string) (*circuit.Conn, error) {
	select {
	case connection := <-q.streams:
		return connection, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func exchangeTestSeat(t *testing.T, attempt string) *seatHost {
	t.Helper()
	workspace := t.TempDir()
	host := &seatHost{seat: runseat.Seat{RunID: "drun_x", SeatID: "seat_" + attempt, AttemptID: attempt, ExchangeCircuitID: "circuit_x"},
		workspace: workspace, artifacts: filepath.Join(workspace, "artifacts")}
	if err := os.MkdirAll(host.artifacts, 0o755); err != nil {
		t.Fatal(err)
	}
	return host
}

func holdTestArtifact(t *testing.T, host *seatHost, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(host.artifacts, digest), data, 0o444); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestWorkerExchangeRoutesStreamsBySeat(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exchange := newWorkerExchange()
	transport := queuedTransport{streams: make(chan *circuit.Conn, 4)}
	a, b := exchangeTestSeat(t, "att_a"), exchangeTestSeat(t, "att_b")
	exchange.attach(ctx, transport, a)
	exchange.attach(ctx, transport, b)
	digestA := holdTestArtifact(t, a, []byte("state of seat a"))
	digestB := holdTestArtifact(t, b, []byte("state of seat b, longer"))

	get := func(attempt, digest string) runseat.ExchangeHeader {
		t.Helper()
		local, remote := net.Pipe()
		defer local.Close()
		transport.streams <- &circuit.Conn{Conn: remote, Metadata: map[string]string{exchangeOperation: runseat.ExchangeGet,
			exchangeSHA256: digest, exchangeAttempt: attempt, exchangeRun: "drun_x", exchangeFromSeat: "seat_reader"}}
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

	if header := get("att_b", digestB); !header.OK || header.SizeBytes != int64(len("state of seat b, longer")) {
		t.Fatalf("get from b: %+v", header)
	}
	if header := get("att_a", digestA); !header.OK || header.SizeBytes != int64(len("state of seat a")) {
		t.Fatalf("get from a: %+v", header)
	}
	if header := get("att_a", digestB); header.OK {
		t.Fatal("seat a served a file only b holds")
	}
	if header := get("att_z", digestA); header.OK || header.Error != "unknown seat attempt or artifact" {
		t.Fatalf("a stream for no seat of this Worker: %+v", header)
	}

	if exchange.local("att_a") != a || exchange.local("att_z") != nil {
		t.Fatal("local seats by attempt")
	}
	path, failure := b.copyFrom(a, digestA, int64(len("state of seat a")))
	if failure != nil || path != filepath.Join(b.artifacts, digestA) {
		t.Fatalf("copy from a: %q %v", path, failure)
	}
	if _, failure := b.copyFrom(a, digestA, 3); failure == nil {
		t.Fatal("a copy of another size")
	}
}

func TestWorkerExchangeWithoutCircuit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exchange := newWorkerExchange()
	a, b := exchangeTestSeat(t, "att_a"), exchangeTestSeat(t, "att_b")
	a.seat.ExchangeCircuitID, b.seat.ExchangeCircuitID = "", ""
	exchange.attach(ctx, nil, a)
	exchange.attach(ctx, nil, b)
	digest := holdTestArtifact(t, a, []byte("weights"))
	if exchange.local("att_a") != a || len(exchange.circuits) != 0 {
		t.Fatal("a seat without a circuit is not a local seat, or opened a circuit")
	}
	if _, failure := b.copyFrom(a, digest, int64(len("weights"))); failure != nil {
		t.Fatal(failure)
	}
}

func TestWorkerExchangeDetachesSeats(t *testing.T) {
	exchange := newWorkerExchange()
	transport := queuedTransport{streams: make(chan *circuit.Conn, 1)}
	first, cancelFirst := context.WithCancel(context.Background())
	second, cancelSecond := context.WithCancel(context.Background())
	exchange.attach(first, transport, exchangeTestSeat(t, "att_a"))
	exchange.attach(second, transport, exchangeTestSeat(t, "att_b"))
	cancelFirst()
	waitFor := func(done func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatal("timed out")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(func() bool { return exchange.local("att_a") == nil })
	exchange.mu.Lock()
	open := exchange.circuits["circuit_x"] != nil
	exchange.mu.Unlock()
	if !open || exchange.local("att_b") == nil {
		t.Fatal("the circuit closed with a seat left")
	}
	cancelSecond()
	waitFor(func() bool {
		exchange.mu.Lock()
		defer exchange.mu.Unlock()
		return len(exchange.circuits) == 0 && len(exchange.seats) == 0
	})
}
