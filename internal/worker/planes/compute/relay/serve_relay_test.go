//go:build unix

package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

func TestServeSeatOnAHomeWorkerAnswersThroughARelay(t *testing.T) {

	public := computetest.NewDirectServer(t)
	token := computetest.TLSToken(t)
	relay := runseat.Relay{RunID: "drun_serve", RelayID: "rl_serve0123456789abcdef0123456789", ExpiresAt: time.Now().Add(time.Hour),
		Serve: &runseat.ServeRelay{TicketSHA256: computetest.TLSDigest(token)}}
	payload, _ := json.Marshal(relay)
	relaySpec := domain.Spec{Kind: domain.KindRunRelay, Payload: payload}
	relays := NewRelayHandler(public)
	if err := relays.Validate(relaySpec); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var runtime runcontrol.SeatEndpoint
	relayCtx, stopRelay := context.WithCancel(workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.Unmarshal([]byte(outputs[runseat.RelayProgressRuntime]), &runtime)
	}))
	defer stopRelay()
	relayDone := make(chan domain.Result, 1)
	go func() {
		result, _ := relays.Execute(relayCtx, relaySpec)
		relayDone <- result
	}()
	computetest.WaitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return runtime.BaseURL != ""
	})

	home := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{Relayed: true})
	t.Cleanup(func() { _ = home.Close() })
	mu.Lock()
	back := runseat.ServeBack{RelayID: relay.RelayID, BaseURL: runtime.BaseURL, CertSHA: runtime.TLSCertificateSHA256, Token: token, ExpiresAt: time.Now().Add(time.Hour)}
	mu.Unlock()
	backPayload, _ := json.Marshal(back)
	backSpec := domain.Spec{Kind: domain.KindRunServeBack, Payload: backPayload}
	backs := NewServeBackHandler(home)
	if err := backs.Validate(backSpec); err != nil {
		t.Fatal(err)
	}
	var backUp sync.Once
	upReported := make(chan struct{})
	backCtx, stopBack := context.WithCancel(workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) {
		if outputs[runseat.ServeBackProgressUp] == "true" {
			backUp.Do(func() { close(upReported) })
		}
	}))
	defer stopBack()
	go func() { _, _ = backs.Execute(backCtx, backSpec) }()

	select {
	case <-upReported:
	case <-time.After(5 * time.Second):
		t.Fatal("the back-link never reported itself up")
	}

	scratch := computetest.ShortScratch(t)
	mounts, err := serve.NewServeMounts(scratch, home)
	if err != nil {
		t.Fatal(err)
	}
	directory := runseat.ServeSocketDirectory(scratch)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(directory, "home.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	session := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		_, _ = response.Write([]byte("home answers: " + string(body)))
	})}
	go func() { _ = session.Serve(listener) }()
	t.Cleanup(func() { _ = session.Close() })
	ticket := "ticket-home-serve"
	digest := sha256.Sum256([]byte(ticket))
	const seatID, attemptID = "seat_home_serve", "attempt_home_serve"
	var reply runseat.ServeMountReply
	reply, err = mounts.MountServe(context.Background(), runseat.ServeMount{SeatID: seatID, AttemptID: attemptID, Socket: socket,
		TicketSHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatalf("the serve mount once the back-link is up: %v", err)
	}
	mu.Lock()
	relayBase := runtime.BaseURL
	relayCert := runtime.TLSCertificateSHA256
	mu.Unlock()
	if reply.BaseURL != relayBase || reply.TLSCertificateSHA256 == relayCert {
		t.Fatalf("the seat announces %s pinned to %s; want the relay's host %s and B's own certificate", reply.BaseURL, reply.TLSCertificateSHA256, relayBase)
	}

	client := computetest.ServeMediaClient{BaseURL: reply.BaseURL, Fingerprint: reply.TLSCertificateSHA256, SeatID: seatID, Ticket: ticket}

	first, _ := http.NewRequest(http.MethodPost, client.URL("/ops/serve.call"), strings.NewReader("hello"))
	first.Header.Set("Authorization", "Bearer "+ticket)
	firstResponse, err := client.HTTPClient().Do(first)
	if err != nil {
		t.Fatalf("the first call right after the mount: %v", err)
	}
	answer, _ := io.ReadAll(firstResponse.Body)
	_ = firstResponse.Body.Close()
	if firstResponse.StatusCode != http.StatusOK || string(answer) != "home answers: hello" {
		t.Fatalf("answer %d %q", firstResponse.StatusCode, answer)
	}

	request, _ := http.NewRequest(http.MethodPost, client.URL("/ops/serve.call"), strings.NewReader("x"))
	request.Header.Set("Authorization", "Bearer wrong-ticket")
	response, err := client.HTTPClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong ticket: %d", response.StatusCode)
	}

	call := func() error {
		fresh := &http.Client{Transport: &http.Transport{TLSClientConfig: client.TLSConfig(), DisableKeepAlives: true}}
		request, _ := http.NewRequest(http.MethodPost, client.URL("/ops/serve.call"), strings.NewReader("again"))
		request.Header.Set("Authorization", "Bearer "+ticket)
		response, err := fresh.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK || string(body) != "home answers: again" {
			return fmt.Errorf("%d %q", response.StatusCode, body)
		}
		return nil
	}
	for attempt := range 10 {
		if err := call(); err != nil {
			t.Fatalf("call %d: %v", attempt, err)
		}
	}
	backs.recycle.Store(int64(300 * time.Millisecond))
	time.Sleep(1500 * time.Millisecond)
	for attempt := range 10 {
		if err := call(); err != nil {
			t.Fatalf("call %d after recycling: %v", attempt, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	ownName := relayCert[:32] + "." + relayCert[32:] + ".room-worker.invalid"
	rogue, err := roomworkloads.DialUpgrade(context.Background(), relayBase, runseat.ServeRelayMountPath+"/"+relay.RelayID, relayCert,
		runseat.ServeRelayUpgrade, token, map[string]string{runseat.ServeRelayNamesHeader: ownName})
	if err != nil {
		t.Fatal(err)
	}
	_ = rogue.Close()
	time.Sleep(200 * time.Millisecond)
	if _, err := roomworkloads.DialUpgrade(context.Background(), relayBase, runseat.ServeRelayMountPath+"/"+relay.RelayID, relayCert,
		runseat.ServeRelayUpgrade, token, nil); err != nil {
		t.Fatalf("A's own TLS after a rogue claim of its name: %v", err)
	}

	_, rogueToken, stopRogue := startServeRelay(t, public, "rl_rogue0123456789abcdef0123456789")
	defer stopRogue()
	homeName := reply.TLSCertificateSHA256[:32] + "." + reply.TLSCertificateSHA256[32:] + ".room-worker.invalid"
	rogueBack, err := roomworkloads.DialUpgrade(context.Background(), relayBase, runseat.ServeRelayMountPath+"/rl_rogue0123456789abcdef0123456789",
		relayCert, runseat.ServeRelayUpgrade, rogueToken, map[string]string{runseat.ServeRelayNamesHeader: homeName})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(relayBase)
	upstream, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(upstream, rogueBack); _ = upstream.Close() }()
	go func() { _, _ = io.Copy(rogueBack, upstream); _ = rogueBack.Close() }()
	time.Sleep(500 * time.Millisecond)
	for attempt := range 5 {
		if err := call(); err != nil {
			t.Fatalf("call %d after a relayed proof of B's name: %v", attempt, err)
		}
	}

	stopRelay()
	if result := <-relayDone; result.BytesProcessed == 0 {
		t.Fatal("the relay counted no bytes")
	}
}
