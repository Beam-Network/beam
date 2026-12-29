//go:build unix

package relay

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func startServeRelay(t *testing.T, public *roomworkloads.DirectServer, relayID string) (runcontrol.SeatEndpoint, string, context.CancelFunc) {
	token := computetest.TLSToken(t)
	relay := runseat.Relay{RunID: "drun_serve", RelayID: relayID, ExpiresAt: time.Now().Add(time.Hour),
		Serve: &runseat.ServeRelay{TicketSHA256: computetest.TLSDigest(token)}}
	payload, _ := json.Marshal(relay)
	spec := domain.Spec{Kind: domain.KindRunRelay, Payload: payload}
	relays := NewRelayHandler(public)
	var mu sync.Mutex
	var runtime runcontrol.SeatEndpoint
	ctx, stop := context.WithCancel(workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.Unmarshal([]byte(outputs[runseat.RelayProgressRuntime]), &runtime)
	}))
	go func() { _, _ = relays.Execute(ctx, spec) }()
	computetest.WaitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return runtime.BaseURL != "" })
	mu.Lock()
	defer mu.Unlock()
	return runtime, token, stop
}

func TestServeRelayRefusesAProofRelayedToTheNamesHolder(t *testing.T) {
	public := computetest.NewDirectServer(t)
	runtime, token, stop := startServeRelay(t, public, "rl_serve0123456789abcdef0123456789")
	defer stop()
	cert := runtime.TLSCertificateSHA256
	ownName := cert[:32] + "." + cert[32:] + ".room-worker.invalid"
	rogue, err := roomworkloads.DialUpgrade(context.Background(), runtime.BaseURL, runseat.ServeRelayMountPath+"/rl_serve0123456789abcdef0123456789", cert,
		runseat.ServeRelayUpgrade, token, map[string]string{runseat.ServeRelayNamesHeader: ownName})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(runtime.BaseURL)
	upstream, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(upstream, rogue); _ = upstream.Close() }()
	go func() { _, _ = io.Copy(rogue, upstream); _ = rogue.Close() }()
	time.Sleep(500 * time.Millisecond)

	if _, err := roomworkloads.DialUpgrade(context.Background(), runtime.BaseURL, runseat.ServeRelayMountPath+"/rl_serve0123456789abcdef0123456789", cert,
		runseat.ServeRelayUpgrade, token, nil); err != nil {
		t.Fatalf("A's own name was routed to a ticket holder: %v", err)
	}
}

func TestOverlappingBackLinksOnOneRelayWorkerKeepServing(t *testing.T) {
	public := computetest.NewDirectServer(t)
	r1, tok1, stop1 := startServeRelay(t, public, "rl_serve0123456789abcdef0123456781")
	defer stop1()
	r2, tok2, stop2 := startServeRelay(t, public, "rl_serve0123456789abcdef0123456782")
	defer stop2()
	home := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{Relayed: true})
	defer home.Close()
	backs := NewServeBackHandler(home)
	run := func(relayID string, rt runcontrol.SeatEndpoint, token string) context.CancelFunc {
		back := runseat.ServeBack{RelayID: relayID, BaseURL: rt.BaseURL, CertSHA: rt.TLSCertificateSHA256, Token: token, ExpiresAt: time.Now().Add(time.Hour)}
		payload, _ := json.Marshal(back)
		ctx, cancel := context.WithCancel(workloadprogress.WithReporter(context.Background(), func(map[string]string) {}))
		done := make(chan struct{})
		go func() {
			_, _ = backs.Execute(ctx, domain.Spec{Kind: domain.KindRunServeBack, Payload: payload})
			close(done)
		}()
		return func() { cancel(); <-done }
	}
	end1 := run("rl_serve0123456789abcdef0123456781", r1, tok1)
	end2 := run("rl_serve0123456789abcdef0123456782", r2, tok2)
	defer end2()
	time.Sleep(300 * time.Millisecond)
	if err := home.Listen(); err != nil {
		t.Fatalf("before: %v", err)
	}
	end1()
	if err := home.Listen(); err != nil {
		t.Fatalf("after the renewed back-link ended, the live one no longer serves: %v", err)
	}
}

func TestServeRelayWakesEveryWaitingClient(t *testing.T) {
	hub := newServeRelayHub(runseat.Relay{Serve: &runseat.ServeRelay{}}, nil)
	results := make(chan time.Duration, 2)
	for range 2 {
		c1, c2 := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, c2) }()
		go func() {
			start := time.Now()
			hub.splice(c1, []byte("x"))
			results <- time.Since(start)
		}()
	}
	time.Sleep(100 * time.Millisecond)
	for range 2 {
		a, b := net.Pipe()
		go func() {
			buf := make([]byte, 10)
			_, _ = b.Read(buf)
			_, _ = b.Write([]byte("y"))
			time.Sleep(50 * time.Millisecond)
			_ = b.Close()
		}()
		hub.keepIdle(a)
	}
	for range 2 {
		if waited := <-results; waited > time.Second {
			t.Fatalf("a waiting client was left for %v with an idle back-connection", waited)
		}
	}
}
