package usage

import (
	"crypto/ed25519"
	"sync"
	"testing"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func playerReporter(t *testing.T) (*Reporter, func() *Connection) {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(nil)
	reporter, err := New(Config{WorkloadID: "wl-1", SessionID: "msn_bench", NodeID: "edge-1", WorkerID: "worker-1", Role: mc.RoleEdge}, key)
	if err != nil {
		t.Fatal(err)
	}
	return reporter, func() *Connection {
		nonce, identity := "nonce-player-00001", "user-1"
		return reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportHLS,
			RequestTargetMS: 6_000, Versions: OnlyV2})
	}
}

func registered(reporter *Reporter, connection *Connection) bool {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	return reporter.connections[connection.ID()] == connection
}

func TestBytesInFlightOfAClosedConnection(t *testing.T) {
	reporter, open := playerReporter(t)
	connection := open()
	at := reporter.NowMS()
	connection.Begin(at)
	connection.Begin(at)
	connection.CloseExpired()
	connection.Finish(at, 1000, mc.ClassHD, true)
	reporter.Flush()
	if !registered(reporter, connection) {
		t.Fatal("the row went with an answer in flight")
	}
	connection.Finish(at, 500, mc.ClassHD, true)
	if _, bytes := connection.Totals(at); bytes != 1500 {
		t.Fatal(bytes)
	}
	connection.mu.Lock()
	closed := !connection.closedAt.IsZero()
	connection.mu.Unlock()
	if !closed {
		t.Fatal("still open after its last answer")
	}
}

func TestReplaceRace(t *testing.T) {
	reporter, open := playerReporter(t)
	for range 3_000 {
		old, next := open(), open()
		at := reporter.NowMS()
		const answers = 4
		for range answers {
			old.Begin(at)
		}
		next.Begin(at)
		var group sync.WaitGroup
		group.Add(answers + 1)
		for range answers {
			go func() {
				defer group.Done()
				old.Finish(at+1, 10, mc.ClassHD, true)
			}()
		}
		go func() {
			defer group.Done()
			old.Replace(next, at)
		}()
		group.Wait()
		next.Finish(at+2, 0, "", false)
		next.mu.Lock()
		inflight := next.presence.(*requests).inflight
		next.mu.Unlock()
		_, first := old.Totals(at)
		_, second := next.Totals(at)
		if inflight != 0 || first+second != 10*answers {
			t.Fatalf("%d in flight, %d + %d bytes", inflight, first, second)
		}
	}
}
