package seat

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planeapi/shared"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type workerExchange struct {
	mu       sync.Mutex
	circuits map[string]*exchangeCircuit

	seats map[string]*exchangeSeat
}

type exchangeCircuit struct {
	seats  map[string]*exchangeSeat
	cancel context.CancelFunc
}

type exchangeSeat struct {
	host *seatHost
	ctx  context.Context
}

func newWorkerExchange() *workerExchange {
	return &workerExchange{circuits: map[string]*exchangeCircuit{}, seats: map[string]*exchangeSeat{}}
}

func (e *workerExchange) attach(ctx context.Context, transport ExchangeTransport, host *seatHost) {
	circuitID, attempt := host.seat.ExchangeCircuitID, host.seat.AttemptID
	entry := &exchangeSeat{host: host, ctx: ctx}
	e.mu.Lock()
	e.seats[attempt] = entry
	var circuit *exchangeCircuit
	if transport != nil && circuitID != "" {
		circuit = e.circuits[circuitID]
		if circuit == nil {
			accept, cancel := context.WithCancel(context.Background())
			circuit = &exchangeCircuit{seats: map[string]*exchangeSeat{}, cancel: cancel}
			e.circuits[circuitID] = circuit

			shared.Go(func() { e.acceptLoop(accept, transport, circuitID) })
		}
		circuit.seats[attempt] = entry
	}
	e.mu.Unlock()
	context.AfterFunc(ctx, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.seats[attempt] == entry {
			delete(e.seats, attempt)
		}
		if circuit == nil {
			return
		}
		if circuit.seats[attempt] == entry {
			delete(circuit.seats, attempt)
		}
		if len(circuit.seats) == 0 && e.circuits[circuitID] == circuit {
			delete(e.circuits, circuitID)
			circuit.cancel()
		}
	})
}

func (e *workerExchange) acceptLoop(ctx context.Context, transport ExchangeTransport, circuitID string) {
	for {
		connection, err := transport.AcceptFor(ctx, runseat.ExchangeProtocol, circuitID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("exchange circuit %s: accept: %v", circuitID, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		e.mu.Lock()
		var seat *exchangeSeat
		if circuit := e.circuits[circuitID]; circuit != nil {
			seat = circuit.seats[connection.Metadata[exchangeAttempt]]
		}
		e.mu.Unlock()
		if seat == nil {
			_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: "unknown seat attempt or artifact"})
			_ = connection.Close()
			continue
		}
		go seat.host.serveExchangeStream(seat.ctx, connection)
	}
}

func (e *workerExchange) local(attemptID string) *seatHost {
	e.mu.Lock()
	defer e.mu.Unlock()
	if seat := e.seats[attemptID]; seat != nil {
		return seat.host
	}
	return nil
}

func (s *seatHost) copyFrom(source *seatHost, digest string, size int64) (string, *seatFailure) {
	file, err := os.Open(filepath.Join(source.artifacts, digest))
	if err != nil {
		return "", failf("input_unavailable", true, "seat %s of this Worker does not hold %s: %v", source.seat.SeatID, digest, err)
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || info.Size() != size {
		return "", failf("artifact_digest_mismatch", true, "seat %s of this Worker holds another size of %s", source.seat.SeatID, digest)
	}
	return s.receive(file, digest, size)
}
