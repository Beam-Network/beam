package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	roomworkloadhandlers "github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const (
	testListenAddr    = "127.0.0.1:0"
	testAdvertiseURL  = "https://127.0.0.1:{port}"
	testWCPAddress    = "orchestrator.example.com:9443"
	probeKindPath     = "listener-probe"
	probeSessionID    = "probe"
	probeAnswerStatus = http.StatusTeapot
)

var (
	roomCapabilities    = []string{"room.message", contracts.RoomMessageDirectCapability, "room.stream", contracts.RoomStreamDirectCapability}
	computeCapabilities = []string{runseat.Capability, runseat.ServeCapability, runseat.WorkspaceCapability, runseat.RelayCapability}

	roomsSharing     = &roomsPlane{mode: roomsPlaneIntegrated, sharesListener: true}
	roomsOwnListener = &roomsPlane{mode: roomsPlaneProcess}
)

func TestRunListenerStartupFailsClosed(t *testing.T) {
	seat := []string{runseat.Capability}
	cases := []struct {
		name                        string
		capabilities                []string
		runAddr, runAdvertise, room string
		valid                       bool
	}{
		{"unset shares the rooms listener", seat, "", "", "0.0.0.0:9480", true},
		{"own listener", seat, "0.0.0.0:9490", "https://worker.example.com:{port}", "0.0.0.0:9480", true},
		{"own listener without rooms", seat, "0.0.0.0:9490", "https://worker.example.com:9490", "", true},
		{"address without advertise URL", seat, "0.0.0.0:9490", "", "", false},
		{"advertise URL without address", seat, "", "https://worker.example.com:9490", "", false},
		{"address without port", seat, "worker.example.com", "https://worker.example.com:9490", "", false},
		{"plain http advertise URL", seat, "0.0.0.0:9490", "http://worker.example.com:9490", "", false},
		{"advertise URL with credentials", seat, "0.0.0.0:9490", "https://user@worker.example.com:9490", "", false},
		{"without run.seat", roomCapabilities, "0.0.0.0:9490", "https://worker.example.com:9490", "0.0.0.0:9480", false},
		{"same port as rooms", seat, "0.0.0.0:9480", "https://worker.example.com:9480", "0.0.0.0:9480", false},
		{"same port, wildcard rooms", seat, "10.0.0.2:9480", "https://worker.example.com:9480", ":9480", false},
		{"same port, other hosts", seat, "10.0.0.2:9480", "https://worker.example.com:9480", "10.0.0.3:9480", true},
		{"both on ephemeral ports", seat, "127.0.0.1:0", testAdvertiseURL, "127.0.0.1:0", true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			err := validateRunListenerStartup(test.capabilities, test.runAddr, test.runAdvertise, test.room)
			if (err == nil) != test.valid {
				t.Fatalf("validateRunListenerStartup(%v, %q, %q, %q) = %v", test.capabilities, test.runAddr, test.runAdvertise, test.room, err)
			}
		})
	}
}

func TestComputeListenerFlags(t *testing.T) {
	shared := (&workerFlags{roomMessageAddr: "0.0.0.0:9480", roomMessageAdvertiseURL: "https://w:9480"}).computeListener()
	if shared.own || !shared.configured() || shared.addr != "0.0.0.0:9480" {
		t.Fatalf("without run-addr compute shares the rooms listener: %+v", shared)
	}
	own := (&workerFlags{roomMessageAddr: "0.0.0.0:9480", roomMessageAdvertiseURL: "https://w:9480",
		runAddr: "0.0.0.0:9490", runAdvertiseURL: "https://w:9490"}).computeListener()
	if !own.own || !own.configured() || own.addr != "0.0.0.0:9490" || own.advertiseURL != "https://w:9490" {
		t.Fatalf("run-addr is compute's own listener: %+v", own)
	}

	half := (&workerFlags{roomMessageAddr: "0.0.0.0:9480", roomMessageAdvertiseURL: "https://w:9480", runAddr: "0.0.0.0:9490"}).computeListener()
	if !half.own || half.configured() || half.none() {
		t.Fatalf("half a run pair: %+v", half)
	}
	if relayed := (&workerFlags{}).computeListener(); !relayed.none() || relayed.own {
		t.Fatalf("no listener: %+v", relayed)
	}
}

func TestComputeSharesRoomsListenerWithoutRunAddr(t *testing.T) {
	host, compute := newTestPlaneHost(t), &computePlane{}
	flags := &workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL, actionScratch: t.TempDir()}
	capabilities, listeners, err := wireDirectListeners(host, flags, append(slices.Clone(roomCapabilities), computeCapabilities...), compute, roomsSharing)
	if err != nil {
		t.Fatal(err)
	}
	if listeners.rooms == nil || listeners.run != listeners.rooms || listeners.relayed != nil {
		t.Fatalf("compute must share the rooms listener: %+v", listeners)
	}

	if _, _, err := wireDirectListeners(newTestPlaneHost(t), flags, append(slices.Clone(roomCapabilities), computeCapabilities...),
		&computePlane{}, roomsOwnListener); !errors.Is(err, errRoomsPlaneShared) {
		t.Fatalf("rooms process on a shared listener: %v", err)
	}
	if !contains(capabilities, runseat.ServeRelayCapability) {
		t.Fatalf("run.relay on the shared listener lists serve.relay: %v", capabilities)
	}
	roomsURL, _ := probe(t, listeners.rooms)
	reply := mountServe(t, compute, flags.actionScratch)
	if reply.BaseURL != roomsURL {
		t.Fatalf("serve base URL %q, want the shared listener's %q", reply.BaseURL, roomsURL)
	}
	if !slices.Contains(listeners.rooms.ServerNames(), workertls.ServerName(reply.TLSCertificateSHA256)) {
		t.Fatal("the serve fingerprint must be the shared listener's")
	}
}

func TestComputeMountsOnRunListener(t *testing.T) {
	host, compute := newTestPlaneHost(t), &computePlane{}
	flags := &workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL,
		runAddr: testListenAddr, runAdvertiseURL: testAdvertiseURL, actionScratch: t.TempDir()}
	all := append(slices.Clone(roomCapabilities), computeCapabilities...)
	capabilities, listeners, err := wireDirectListeners(host, flags, all, compute, roomsOwnListener)
	if err != nil {
		t.Fatal(err)
	}
	if listeners.rooms != nil || listeners.run == nil || listeners.relayed != nil {
		t.Fatalf("compute binds its own listener and lends rooms none: %+v", listeners)
	}
	if !contains(capabilities, runseat.ServeRelayCapability) || contains(capabilities, runseat.ServeRelayedCapability) {
		t.Fatalf("run.relay on the compute listener lists serve.relay only: %v", capabilities)
	}
	rooms := roomsPlaneFor(t, flags, all, roomsPlaneIntegrated, listeners.rooms)
	roomsURL, roomsFingerprint := probe(t, rooms.Direct)
	runURL, runFingerprint := probe(t, listeners.run)
	if roomsURL == runURL || roomsFingerprint == runFingerprint {
		t.Fatalf("rooms %q (%s) and compute %q (%s) must differ", roomsURL, roomsFingerprint, runURL, runFingerprint)
	}

	reply := mountServe(t, compute, flags.actionScratch)
	if reply.BaseURL != runURL {
		t.Fatalf("serve base URL %q, want the compute listener's %q", reply.BaseURL, runURL)
	}
	serveName := workertls.ServerName(reply.TLSCertificateSHA256)
	if !slices.Contains(listeners.run.ServerNames(), serveName) || slices.Contains(rooms.Direct.ServerNames(), serveName) {
		t.Fatal("the serve fingerprint must be the compute listener's only")
	}

	if status, err := pinnedGet(runURL, runFingerprint); err != nil || status != probeAnswerStatus {
		t.Fatalf("compute probe on the compute listener: %d, %v", status, err)
	}
	if _, err := pinnedGet(roomsURL, runFingerprint); err == nil {
		t.Fatal("the rooms listener must not serve the compute certificate")
	}
	if status, err := pinnedGet(runURL, roomsFingerprint); err == nil {
		t.Fatalf("the compute listener must not serve the rooms certificate (status %d)", status)
	}
}

func TestRunListenerWithoutRooms(t *testing.T) {
	host, compute := newTestPlaneHost(t), &computePlane{}
	flags := &workerFlags{roomMessageAddr: "127.0.0.1:1", roomMessageAdvertiseURL: testAdvertiseURL,
		runAddr: testListenAddr, runAdvertiseURL: testAdvertiseURL, actionScratch: t.TempDir()}
	_, listeners, err := wireDirectListeners(host, flags, slices.Clone(computeCapabilities), compute, roomsOwnListener)
	if err != nil {
		t.Fatal(err)
	}
	if listeners.rooms != nil || listeners.run == nil {
		t.Fatalf("only the compute listener binds: %+v", listeners)
	}
	runURL, _ := probe(t, listeners.run)
	if reply := mountServe(t, compute, flags.actionScratch); reply.BaseURL != runURL {
		t.Fatalf("serve base URL %q, want %q", reply.BaseURL, runURL)
	}
}

func TestComputeRelayedWithoutListener(t *testing.T) {
	host, compute := newTestPlaneHost(t), &computePlane{}
	flags := &workerFlags{wcpAddress: testWCPAddress, actionScratch: t.TempDir()}
	capabilities, listeners, err := wireDirectListeners(host, flags,
		[]string{runseat.Capability, runseat.ServeCapability, runseat.WorkspaceCapability}, compute, roomsOwnListener)
	if err != nil {
		t.Fatal(err)
	}
	if listeners.relayed == nil || listeners.run != nil || listeners.rooms != nil || compute.serveMounts == nil {
		t.Fatalf("a Worker without a listener is relayed: %+v", listeners)
	}
	if !contains(capabilities, runseat.ServeRelayedCapability) {
		t.Fatalf("missing serve.relayed: %v", capabilities)
	}
}

func TestDirectListenerCapabilityRules(t *testing.T) {
	cases := []struct {
		name         string
		flags        workerFlags
		capabilities []string
		wantErr      string
	}{
		{"run.relay without a listener", workerFlags{wcpAddress: testWCPAddress},
			[]string{runseat.Capability, runseat.RelayCapability}, "run.relay requires run.seat and a compute TLS listener"},
		{"half a run pair", workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL, runAddr: testListenAddr},
			[]string{runseat.Capability, runseat.RelayCapability}, "run-addr and run-advertise-url go together"},
		{"serve without listener nor orchestrator", workerFlags{},
			[]string{runseat.Capability, runseat.ServeCapability}, "need an orchestrator"},
		{"serve with half the rooms pair", workerFlags{roomMessageAddr: testListenAddr, wcpAddress: testWCPAddress},
			[]string{runseat.Capability, runseat.ServeCapability}, "or neither"},
		{"run-addr without run.seat", workerFlags{roomMessageAddr: testListenAddr, roomMessageAdvertiseURL: testAdvertiseURL, runAddr: testListenAddr, runAdvertiseURL: testAdvertiseURL},
			slices.Clone(roomCapabilities), "they need run.seat"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			flags := test.flags
			flags.actionScratch = t.TempDir()
			_, _, err := wireDirectListeners(newTestPlaneHost(t), &flags, test.capabilities, &computePlane{}, roomsSharing)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error %v, want %q", err, test.wantErr)
			}
		})
	}
}

func newTestPlaneHost(t *testing.T) *planeHost {
	t.Helper()
	host := &planeHost{registry: runtime.NewRegistry()}
	t.Cleanup(host.close)
	return host
}

func probe(t *testing.T, server *roomworkloadhandlers.DirectServer) (string, string) {
	t.Helper()
	baseURL, fingerprint, unmount, err := server.Mount(probeKindPath, probeSessionID, time.Now().Add(time.Hour),
		func(response http.ResponseWriter, _ *http.Request, _ []string) {
			response.WriteHeader(probeAnswerStatus)
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unmount)
	return baseURL, fingerprint
}

func mountServe(t *testing.T, compute *computePlane, scratch string) runseat.ServeMountReply {
	t.Helper()
	if compute.serveMounts == nil {
		t.Fatal("serve mounts are not set")
	}
	absolute, err := filepath.Abs(scratch)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("ticket"))
	reply, err := compute.serveMounts.MountServe(context.Background(), runseat.ServeMount{
		SeatID: "seat-1", AttemptID: "attempt-1", TicketSHA256: hex.EncodeToString(digest[:]),
		ExpiresAt: time.Now().Add(time.Hour), Socket: filepath.Join(runseat.ServeSocketDirectory(absolute), "seat-1.sock")})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func pinnedGet(baseURL, fingerprint string) (int, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return 0, err
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		ServerName: workertls.ServerName(fingerprint), MinVersion: tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			sum := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != fingerprint {
				return errors.New("not the pinned certificate")
			}
			return nil
		}}}}
	defer client.CloseIdleConnections()
	response, err := client.Get("https://" + parsed.Host + "/v1/" + probeKindPath + "/" + probeSessionID)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	return response.StatusCode, nil
}
