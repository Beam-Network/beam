//go:build unix

package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

type relayRig struct {
	runtime runcontrol.SeatEndpoint
	tokens  map[string]string
	cancel  context.CancelFunc
	done    chan error
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	server := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	rig := &relayRig{tokens: map[string]string{"agent_a": computetest.TLSToken(t), "agent_b": computetest.TLSToken(t)}, done: make(chan error, 1)}
	relay := runseat.Relay{RunID: "drun_relay", RelayID: "rl_0123456789abcdef0123456789abcdef", ExpiresAt: time.Now().Add(time.Hour), Agents: []runseat.RelayAgent{
		{AgentID: "agent_a", TicketSHA256: computetest.TLSDigest(rig.tokens["agent_a"]), ExpiresAt: time.Now().Add(time.Hour)},
		{AgentID: "agent_b", TicketSHA256: computetest.TLSDigest(rig.tokens["agent_b"]), ExpiresAt: time.Now().Add(time.Hour)},
	}}
	payload, _ := json.Marshal(relay)
	spec := domain.Spec{Kind: domain.KindRunRelay, Payload: payload}
	handler := NewRelayHandler(server)
	if err := handler.Validate(spec); err != nil {
		t.Fatal(err)
	}
	runtimes := make(chan runcontrol.SeatEndpoint, 8)
	ctx, cancel := context.WithCancel(workloadprogress.WithReporter(context.Background(), func(outputs map[string]string) {
		var runtime runcontrol.SeatEndpoint
		if json.Unmarshal([]byte(outputs[runseat.RelayProgressRuntime]), &runtime) == nil {
			select {
			case runtimes <- runtime:
			default:
			}
		}
	}))
	rig.cancel = cancel
	go func() {
		_, err := handler.Execute(ctx, spec)
		rig.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-rig.done:
		case <-time.After(5 * time.Second):
			t.Error("the relay did not end")
		}
	})
	select {
	case rig.runtime = <-runtimes:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay reported no endpoint")
	}
	if rig.runtime.Protocol != runcontrol.RunRelaysProtocol || rig.runtime.Host != "" || rig.runtime.TLSCertificateSHA256 == "" {
		t.Fatalf("runtime %+v", rig.runtime)
	}
	return rig
}

func (rig *relayRig) dial(t *testing.T, relayID string, header http.Header) (net.Conn, *http.Response) {
	t.Helper()
	endpoint, err := url.Parse(rig.runtime.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	pin, _ := hex.DecodeString(rig.runtime.TLSCertificateSHA256)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", endpoint.Host, &tls.Config{
		ServerName: workertls.ServerName(rig.runtime.TLSCertificateSHA256), MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			digest := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(digest[:], pin) != 1 {
				return errors.New("the certificate is not the pinned one")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, strings.TrimRight(rig.runtime.BaseURL, "/")+"/v1/"+runseat.RelayMountPath+"/"+relayID, nil)
	request.Header = header
	if err := request.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, response
	}
	if response.Header.Get("Upgrade") != runcontrol.RunRelayUpgrade {
		t.Fatalf("101 upgrades to %q", response.Header.Get("Upgrade"))
	}
	return &lanes.UpgradedConn{Conn: conn, Reader: reader}, response
}

func relayHeader(token string) http.Header {
	header := http.Header{"Connection": {"Upgrade"}, "Upgrade": {runcontrol.RunRelayUpgrade}}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return header
}

func (rig *relayRig) agent(t *testing.T, agent string) net.Conn {
	t.Helper()
	conn, response := rig.dial(t, "rl_0123456789abcdef0123456789abcdef", relayHeader(rig.tokens[agent]))
	if conn == nil {
		t.Fatalf("agent %s: %d", agent, response.StatusCode)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func relayRefusal(t *testing.T, response *http.Response) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(response.Body).Decode(&body)
	return body.Code
}

func exchange(t *testing.T, from, to net.Conn, payload []byte) {
	t.Helper()
	errs := make(chan error, 1)
	go func() {
		_, err := from.Write(payload)
		errs <- err
	}()
	got := make([]byte, len(payload))
	_ = to.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(to, got); err != nil {
		t.Fatalf("read the relayed bytes: %v", err)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("the relayed bytes differ")
	}
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	for index := range data {
		data[index] = byte(index*131 + 7)
	}
	return data
}

func TestRelayRefusesRequestsWithoutUpgradeOrTicket(t *testing.T) {
	rig := newRelayRig(t)
	relayID := "rl_0123456789abcdef0123456789abcdef"
	if _, response := rig.dial(t, relayID, http.Header{"Authorization": {"Bearer " + rig.tokens["agent_a"]}}); response.StatusCode != http.StatusUpgradeRequired || relayRefusal(t, response) != "upgrade_required" {
		t.Fatalf("no upgrade: %d", response.StatusCode)
	}
	if _, response := rig.dial(t, relayID, relayHeader("")); response.StatusCode != http.StatusUnauthorized || relayRefusal(t, response) != "relay_forbidden" {
		t.Fatalf("no ticket: %d", response.StatusCode)
	}
	if _, response := rig.dial(t, relayID, relayHeader(computetest.TLSToken(t))); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("another token: %d", response.StatusCode)
	}
	if _, response := rig.dial(t, "rl_ffffffffffffffffffffffffffffffff", relayHeader(rig.tokens["agent_a"])); response.StatusCode != http.StatusNotFound {
		t.Fatalf("another relay: %d", response.StatusCode)
	}
}

func TestRelaySplicesTheTwoAgents(t *testing.T) {
	rig := newRelayRig(t)
	a := rig.agent(t, "agent_a")
	b := rig.agent(t, "agent_b")
	exchange(t, a, b, randomBytes(t, 3<<20))
	exchange(t, b, a, randomBytes(t, 1<<20+17))

	_ = a.Close()
	_ = b.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := b.Read(make([]byte, 1)); err == nil {
		t.Fatal("the other agent's connection outlived the splice")
	}
}

func TestRelayReplacesAnAgentsConnection(t *testing.T) {
	rig := newRelayRig(t)
	a := rig.agent(t, "agent_a")
	b := rig.agent(t, "agent_b")
	exchange(t, a, b, []byte("first link"))

	again := rig.agent(t, "agent_a")
	for _, conn := range []net.Conn{a, b} {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatal("a connection of the replaced splice still reads")
		}
	}
	bAgain := rig.agent(t, "agent_b")
	exchange(t, again, bAgain, []byte("second link"))
	exchange(t, bAgain, again, []byte("both ways"))
}

func TestRelayClosesAConnectionWhoseOtherAgentNeverComes(t *testing.T) {
	previous := relayPairWait
	relayPairWait = 200 * time.Millisecond
	t.Cleanup(func() { relayPairWait = previous })
	rig := newRelayRig(t)
	a := rig.agent(t, "agent_a")
	_ = a.SetReadDeadline(time.Now().Add(5 * time.Second))
	started := time.Now()
	if _, err := a.Read(make([]byte, 1)); err == nil {
		t.Fatal("a lone connection read bytes")
	}
	if waited := time.Since(started); waited > 3*time.Second {
		t.Fatalf("a lone connection waited %s", waited)
	}
}

func TestRelayEndsItsConnectionsWhenStopped(t *testing.T) {
	rig := newRelayRig(t)
	a := rig.agent(t, "agent_a")
	b := rig.agent(t, "agent_b")
	exchange(t, a, b, []byte("before the release"))
	rig.cancel()
	select {
	case err := <-rig.done:
		if err != nil {
			t.Fatalf("a released relay ended with %v", err)
		}
		rig.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not end")
	}
	var once sync.Once
	for _, conn := range []net.Conn{a, b} {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); err == nil {
			once.Do(func() { t.Error("a connection outlived its relay") })
		}
	}
	if _, response := rig.dial(t, "rl_0123456789abcdef0123456789abcdef", relayHeader(rig.tokens["agent_a"])); response.StatusCode != http.StatusNotFound {
		t.Fatalf("a released relay is still mounted: %d", response.StatusCode)
	}
}
