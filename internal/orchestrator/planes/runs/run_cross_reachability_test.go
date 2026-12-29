//go:build unix

package runs

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	computerelay "github.com/Beam-Network/beam/internal/worker/planes/compute/relay"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type crossRing struct {
	t       *testing.T
	ctx     context.Context
	orchs   map[string]*crossOrchestrator
	seats   []string
	workers []*gateWorker
	hotkeys []string
}

func newCrossRing(t *testing.T, ctx context.Context, a, b *crossOrchestrator, placements [][2]string) *crossRing {
	t.Helper()
	ring := &crossRing{t: t, ctx: ctx, orchs: map[string]*crossOrchestrator{a.hotkey: a, b.hotkey: b}}
	for index, placement := range placements {
		orchestrator := ring.orchs[placement[0]]
		seatID := fmt.Sprintf("seat_%d", index)
		orchestrator.hold(seatID, placement[1], &runcontrol.SeatOfferStreams{})
		ring.seats = append(ring.seats, seatID)
		ring.workers = append(ring.workers, orchestrator.workers[placement[1]])
		ring.hotkeys = append(ring.hotkeys, placement[0])
	}
	return ring
}

func (ring *crossRing) admit(a, b *crossOrchestrator) string {
	token := crossToken(ring.t)
	a.admit(a.offer(1, crossOf(token, 1, b.crossPeers())))
	b.admit(b.offer(1, crossOf(token, 1, a.crossPeers())))
	return token
}

func (ring *crossRing) rounds(n int) {
	t := ring.t
	circuitID := runExchangeCircuitID(crossRun)
	count := len(ring.seats)
	outgoing := make([]*circuit.Conn, count)
	incoming := make([]*circuit.Conn, count)
	var wg sync.WaitGroup
	errs := make(chan error, 2*count)
	for i := range count {
		next := (i + 1) % count
		from, to := ring.workers[i], ring.workers[next]
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ring.ctx, 60*time.Second)
			defer cancel()
			conn, err := to.circuits.AcceptFor(ctx, runseat.StreamProtocol, circuitID)
			if err != nil {
				errs <- fmt.Errorf("%s accepts %s's stream: %w", to.id, from.id, err)
				return
			}
			incoming[next] = conn
		}()
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ring.ctx, 60*time.Second)
			defer cancel()
			conn, err := from.circuits.Dial(ctx, circuitID, to.node, circuit.OpenRequest{Protocol: runseat.StreamProtocol,
				Metadata: map[string]string{"run_id": crossRun, "from": ring.seats[i]}})
			if err != nil {
				errs <- fmt.Errorf("%s (%s) opens a stream to %s (%s): %w", ring.seats[i], from.id, ring.seats[next], to.id, err)
				return
			}
			outgoing[i] = conn
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, conn := range append(outgoing, incoming...) {
			if conn != nil {
				_ = conn.Close()
			}
		}
	})
	for i := range count {
		if incoming[(i+1)%count].Metadata["from"] != ring.seats[i] {
			t.Fatalf("%s's stream came from %s", ring.seats[(i+1)%count], incoming[(i+1)%count].Metadata["from"])
		}
	}
	for round := range n {
		var sent sync.WaitGroup
		for i := range count {
			frame := []byte(fmt.Sprintf("round %02d from %s", round, ring.seats[i]))
			sent.Add(1)
			go func() {
				defer sent.Done()
				_, _ = outgoing[i].Write(frame)
			}()
		}
		for i := range count {
			want := []byte(fmt.Sprintf("round %02d from %s", round, ring.seats[i]))
			got := make([]byte, len(want))
			conn := incoming[(i+1)%count]
			_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("round %d: %s read %q from %s (%v)", round, ring.seats[(i+1)%count], got, ring.seats[i], err)
			}
		}
		sent.Wait()
	}
}

func TestCrossRingWithAHomeWorkerCompletesTenRounds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newCrossOrchestrator(t, ctx, "5ringa", "worker_a1", "home_a2")
	b := newCrossOrchestrator(t, ctx, "5ringb", "worker_b1", "worker_b2")
	ring := newCrossRing(t, ctx, a, b, [][2]string{{"5ringa", "worker_a1"}, {"5ringb", "worker_b1"}, {"5ringa", "home_a2"}, {"5ringb", "worker_b2"}})
	ring.admit(a, b)

	home := a.workers["home_a2"]
	for _, plan := range []circuit.Plan{a.workers["worker_a1"].circuits.Plans()[0], b.workers["worker_b1"].circuits.Plans()[0]} {
		peer, ok := plan.Peer(home.node)
		if len(plan.Peers) != 4 || !ok || !peer.DialOnly() {
			t.Fatalf("the run circuit: %+v", plan.Peers)
		}
	}
	if rule, known := b.workers["worker_b1"].circuits.LinkRule(runExchangeCircuitID(crossRun), home.node); !known || rule != circuit.LinkWait {
		t.Fatalf("worker_b1's rule for the home Worker: %v %t (want it to wait for its dial)", rule, known)
	}
	ring.rounds(10)
}

func TestCrossRingWithTwoHomeWorkersRelaysTheirPair(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newCrossOrchestrator(t, ctx, "5ringa", "worker_a1", "home_a2")
	b := newCrossOrchestrator(t, ctx, "5ringb", "worker_b1", "home_b2")
	ring := newCrossRing(t, ctx, a, b, [][2]string{{"5ringa", "worker_a1"}, {"5ringb", "worker_b1"}, {"5ringa", "home_a2"}, {"5ringb", "home_b2"}})
	ring.admit(a, b)

	server := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	token := func() string {
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	digest := func(value string) string {
		sum := sha256.Sum256([]byte(value))
		return hex.EncodeToString(sum[:])
	}
	tokens := map[string]string{"seat_2": token(), "seat_3": token()}
	relayID := "rl_cross0123456789abcdef0123456789"
	expires := time.Now().Add(time.Hour)
	payload, _ := json.Marshal(runseat.Relay{RunID: crossRun, RelayID: relayID, ExpiresAt: expires, Workers: true, Agents: []runseat.RelayAgent{
		{AgentID: "seat_2", TicketSHA256: digest(tokens["seat_2"]), ExpiresAt: expires},
		{AgentID: "seat_3", TicketSHA256: digest(tokens["seat_3"]), ExpiresAt: expires}}})
	var mu sync.Mutex
	var runtime runcontrol.SeatEndpoint
	relayCtx, stopRelay := context.WithCancel(workloadprogress.WithReporter(ctx, func(outputs map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.Unmarshal([]byte(outputs[runseat.RelayProgressRuntime]), &runtime)
	}))
	defer stopRelay()
	go func() {
		_, _ = computerelay.NewRelayHandler(server).Execute(relayCtx, domain.Spec{Kind: domain.KindRunRelay, Payload: payload})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		ready := runtime.BaseURL != ""
		mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the relay reported no endpoint")
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	relayRuntime := runtime
	mu.Unlock()
	route := func(seat, peer, peerHotkey string) *runcontrol.RelayRoute {
		return &runcontrol.RelayRoute{Header: runcontrol.Header{Type: "relay_route", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "rr_" + seat},
			RunID: crossRun, RelayID: relayID, SeatID: seat, AttemptID: "att_" + seat,
			Peer:    runcontrol.RelayPeer{SeatID: peer, AttemptID: "att_" + peer, Hotkey: peerHotkey},
			Runtime: relayRuntime, Ticket: runcontrol.LaneTicketGrant{TicketID: "rt_" + seat, Token: tokens[seat], ExpiresAt: expires.UTC().Format(time.RFC3339)}}
	}
	if ack := a.run.handleRelayRoute(ctx, route("seat_2", "seat_3", b.hotkey)); !ack.Accepted {
		t.Fatalf("a's route: %+v", ack)
	}
	if ack := b.run.handleRelayRoute(ctx, route("seat_3", "seat_2", a.hotkey)); !ack.Accepted {
		t.Fatalf("b's route: %+v", ack)
	}
	homeA, homeB := a.workers["home_a2"], b.workers["home_b2"]
	for _, end := range []struct {
		worker *gateWorker
		token  string
	}{{homeA, tokens["seat_2"]}, {homeB, tokens["seat_3"]}} {

		var plans []circuit.Plan
		for wait := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if plans = end.worker.circuits.Plans(); len(plans) == 1 && len(plans[0].Relays) == 1 {
				break
			}
			if time.Now().After(wait) {
				t.Fatalf("%s's circuit names no relay: %+v", end.worker.id, plans)
			}
		}
		relay := plans[0].Relays[0]
		if len(relay.Tokens) != 1 || relay.Tokens[end.worker.node] != end.token || !strings.HasSuffix(relay.URL, "/"+relayID) {
			t.Fatalf("%s's relay: %+v (want its own end's ticket only)", end.worker.id, relay)
		}
	}
	ring.rounds(10)
}

func TestCrossPlanEndpointFollowsTheListedSeats(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newCrossOrchestrator(t, ctx, "5enda", "worker_w", "worker_old")
	b := newCrossOrchestrator(t, ctx, "5endb", "worker_v")

	old, _ := a.registry.Observation("worker_old")
	old.Capabilities = slices.DeleteFunc(slices.Clone(old.Capabilities), func(capability string) bool { return capability == runseat.CircuitCrossCapability })
	if err := a.registry.UpdateObservation(old, time.Now()); err != nil {
		t.Fatal(err)
	}
	a.hold("seat_0", "worker_w", &runcontrol.SeatOfferStreams{})
	a.hold("seat_2", "worker_w", &runcontrol.SeatOfferStreams{})
	b.hold("seat_1", "worker_v", &runcontrol.SeatOfferStreams{})
	a.run.mu.Lock()
	a.run.seats[runSeatKey(crossRun, "seat_0")].reportedClass = "relay_only"
	a.run.seats[runSeatKey(crossRun, "seat_2")].reportedClass = "direct"
	a.run.readDirect[crossRun] = map[string]bool{"worker_w": true}
	a.run.mu.Unlock()
	token := crossToken(t)
	a.admit(a.offer(1, crossOf(token, 1, b.crossPeers())))
	endpointOf := func() string {
		plans := a.workers["worker_w"].circuits.Plans()
		peer, _ := plans[0].Peer(a.workers["worker_w"].node)
		return peer.Endpoint
	}
	if endpointOf() == "" {
		t.Fatal("a listed seat read direct: the Worker keeps its endpoint")
	}

	a.run.mu.Lock()
	delete(a.run.seats, runSeatKey(crossRun, "seat_2"))
	a.seats = []string{"seat_0"}
	a.run.mu.Unlock()
	a.admit(a.offer(2, crossOf(token, 2, b.crossPeers())))
	if endpointOf() != "" {
		t.Fatal("only a relay_only seat listed: the Worker is dial_only in the cross plan")
	}
	a.run.mu.Lock()
	sticky := a.run.exchange[crossRun].crossLinks
	a.run.mu.Unlock()
	if !sticky {
		t.Fatal("the run's cross plan took home Workers but is not kept so")
	}

	a.run.mu.Lock()
	_, err := a.run.placeOfferPassLocked(&runcontrol.SeatOffer{RunID: crossRun, Streams: &runcontrol.SeatOfferStreams{}, Seats: []runcontrol.OfferSeat{{SeatID: "seat_8"}}},
		time.Now().Add(time.Minute), "", "", nil, false, "worker_old")
	a.run.mu.Unlock()
	if err == nil {
		t.Fatal("a seat of the run was placed on a Worker without circuit.cross")
	}
	a.run.mu.Lock()
	_, err = a.run.placeOfferPassLocked(&runcontrol.SeatOffer{RunID: crossRun, Streams: &runcontrol.SeatOfferStreams{}, Seats: []runcontrol.OfferSeat{{SeatID: "seat_8"}}},
		time.Now().Add(time.Minute), "", "", nil, false, "worker_w")
	a.run.mu.Unlock()
	if err != nil {
		t.Fatalf("a seat of the run on a Worker listing circuit.cross: %v", err)
	}

	a.hold("seat_4", "worker_old", &runcontrol.SeatOfferStreams{})
	a.admit(a.offer(3, crossOf(token, 3, b.crossPeers())))
	plan := a.workers["worker_w"].circuits.Plans()[0]
	if _, named := plan.Peer(a.workers["worker_old"].node); named {
		t.Fatal("a Worker without circuit.cross is in the run's cross plan")
	}
	if peer, ok := plan.Peer(a.workers["worker_w"].node); !ok || peer.Endpoint != "" {
		t.Fatalf("worker_w in the plan: %+v", plan.Peers)
	}
}
