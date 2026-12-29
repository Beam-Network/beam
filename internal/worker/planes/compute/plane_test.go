package compute

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	computeseat "github.com/Beam-Network/beam/internal/worker/planes/compute/seat"
	"github.com/Beam-Network/beam/internal/worker/subsystem"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

type noCircuits struct{}

func (noCircuits) Dial(context.Context, string, string, circuit.OpenRequest) (*circuit.Conn, error) {
	return nil, net.ErrClosed
}
func (noCircuits) AcceptFor(ctx context.Context, _, _ string) (*circuit.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (noCircuits) LinkRule(string, string) (circuit.LinkRule, bool) { return circuit.LinkDial, false }

func kindsOf(plane *Plane) []domain.Kind {
	var kinds []domain.Kind
	for _, handler := range plane.Handlers {
		kinds = append(kinds, handler.Kind())
	}
	return kinds
}

func handlerOf(plane *Plane, kind domain.Kind) runtime.Handler {
	for _, handler := range plane.Handlers {
		if handler.Kind() == kind {
			return handler
		}
	}
	return nil
}

func testConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{NodeID: "node_test", Seats: true,
		Action: subsystem.Config{ActionScratch: filepath.Join(root, "scratch"), ActionCache: filepath.Join(root, "cache")}}
}

func listenerConfig(t *testing.T) Config {
	config := testConfig(t)
	config.Action.ServeSeats, config.Workspace, config.Relay = true, true, true
	config.ListenAddress, config.AdvertiseURL = "127.0.0.1:0", "https://127.0.0.1:{port}"
	return config
}

func TestConfigCheckFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"without run seats", func(c *Config) { c.Seats = false }, "run seats"},
		{"without a node id", func(c *Config) { c.NodeID = "" }, "node id"},
		{"without a scratch root", func(c *Config) { c.Action.ActionScratch = "" }, "scratch"},
		{"listener and relay", func(c *Config) { c.ListenAddress, c.AdvertiseURL, c.Relayed = "127.0.0.1:0", "https://w:{port}", true }, "not both"},
		{"run.relay without a listener", func(c *Config) { c.Relay = true }, "run.relay"},
		{"serve without a listener", func(c *Config) { c.Action.ServeSeats = true }, "serve relay"},
		{"relayed without serve nor workspace", func(c *Config) { c.Relayed = true }, "carries"},
		{"plain http listener", func(c *Config) { c.ListenAddress, c.AdvertiseURL = "127.0.0.1:0", "http://w:9490" }, "TLS listener"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			config := testConfig(t)
			test.change(&config)
			if err := config.Check(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Check() = %v, want %q", err, test.want)
			}
		})
	}
	if err := testConfig(t).Check(); err != nil {
		t.Fatalf("seats alone: %v", err)
	}
	if err := listenerConfig(t).Check(); err != nil {
		t.Fatalf("own listener: %v", err)
	}
}

func TestBuildServesEverySeatOnOneHandlerAndOwnsItsListener(t *testing.T) {
	config := listenerConfig(t)
	plane, err := Build(config, noCircuits{})
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close()
	if !slices.Equal(kindsOf(plane), Kinds(config)) {
		t.Fatalf("kinds %v, want %v", kindsOf(plane), Kinds(config))
	}
	want := []domain.Kind{domain.KindRunRelay, domain.KindRunWorkspace, domain.KindRunSeat}
	if !slices.Equal(Kinds(config), want) {
		t.Fatalf("Kinds = %v, want %v", Kinds(config), want)
	}
	seats, ok := handlerOf(plane, domain.KindRunSeat).(*computeseat.SeatHandler)
	if !ok || seats != plane.Seats {
		t.Fatalf("run.seat runs on %T, want the plane's one seat handler", handlerOf(plane, domain.KindRunSeat))
	}
	if plane.Server == nil || plane.Relayed != nil || plane.ServeMounts == nil || plane.Lanes == nil || plane.GPUGate != nil {
		t.Fatalf("plane %+v", plane)
	}

	digest := sha256.Sum256([]byte("ticket"))
	scratch, _ := filepath.Abs(config.Action.ActionScratch)
	reply, err := plane.ServeMounts.MountServe(context.Background(), runseat.ServeMount{SeatID: "seat-1", AttemptID: "attempt-1",
		TicketSHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Hour),
		Socket: filepath.Join(runseat.ServeSocketDirectory(scratch), "seat-1.sock")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(reply.BaseURL, "https://127.0.0.1:") || reply.TLSCertificateSHA256 == "" {
		t.Fatalf("serve mount %+v", reply)
	}
	if err := plane.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBuildRelayed(t *testing.T) {
	config := testConfig(t)
	config.Action.ServeSeats, config.Workspace, config.Relayed = true, true, true
	plane, err := Build(config, noCircuits{})
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close()
	want := []domain.Kind{domain.KindRunWorkspace, domain.KindRunServeBack, domain.KindRunSeat}
	if !slices.Equal(kindsOf(plane), want) || !slices.Equal(Kinds(config), want) {
		t.Fatalf("kinds %v / %v, want %v", kindsOf(plane), Kinds(config), want)
	}
	if plane.Server != nil || plane.Relayed == nil || plane.ServeMounts == nil {
		t.Fatalf("plane %+v", plane)
	}
}

func TestBuildTakesTheInlineRegistryCredentials(t *testing.T) {
	t.Setenv("BEAM_ACTION_REGISTRY_AUTH", "ghcr.io=user:token")
	plane, err := Build(testConfig(t), noCircuits{})
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close()
	if value, set := os.LookupEnv("BEAM_ACTION_REGISTRY_AUTH"); set {
		t.Fatalf("the inline credentials stayed in the plane's environment: %q", value)
	}
}

func planePair(t *testing.T) (*planeapi.Session, <-chan error) {
	t.Helper()
	listener, err := planeapi.Listen(t.TempDir(), PlaneName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	served := make(chan error, 1)
	go func() {
		conn, err := planeapi.Dial(listener.Path(), planeapi.Hello{Plane: PlaneName, Secret: listener.Secret(), PID: os.Getpid()})
		if err != nil {
			served <- err
			return
		}
		defer conn.Close()
		served <- ServePlane(ctx, conn)
	}()
	acceptContext, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	conn, _, err := listener.Accept(acceptContext)
	if err != nil {
		t.Fatal(err)
	}
	session := planeapi.NewSession(conn, PlaneName, planeapi.SessionHooks{})
	go session.Run()
	t.Cleanup(func() { _ = session.Close() })
	return session, served
}

func TestServePlaneServesTheComputeKinds(t *testing.T) {
	session, _ := planePair(t)
	config := testConfig(t)
	config.Action.ControlAddress = "127.0.0.1:1"
	if err := session.Configure(config); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Ready():
	case <-session.Done():
		t.Fatalf("the plane did not start: %v", session.Err())
	case <-time.After(10 * time.Second):
		t.Fatal("the plane is not ready")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	payload, _ := json.Marshal(runseat.Signal{AttemptID: "attempt-1", AckThrough: 3})
	if _, err := session.Execute(ctx, domain.Spec{WorkloadID: "wl_signal", AttemptID: "att_signal", Kind: domain.KindRunSignal,
		Payload: payload}); err == nil || !strings.Contains(err.Error(), "does not run run.signal") {
		t.Fatalf("the plane ran a run.signal: %v", err)
	}
	if err := session.Validate(ctx, domain.Spec{Kind: domain.KindRunSeat, Payload: json.RawMessage(`{}`)}); err == nil ||
		!strings.Contains(err.Error(), "run seat requires") {
		t.Fatalf("the plane's seat handler validates run seats: %v", err)
	}
}

func TestServePlaneReportsABadConfiguration(t *testing.T) {
	session, served := planePair(t)
	if err := session.Configure(Config{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the plane did not fail")
	}
	if err := session.Err(); !errors.Is(err, planeapi.ErrPlaneGone) || !strings.Contains(err.Error(), "run seats") {
		t.Fatalf("session error %v", err)
	}
	if err := <-served; err == nil {
		t.Fatal("ServePlane returned no error")
	}
}

type fakeGate struct{ settled chan struct{} }

func (g fakeGate) Settled() <-chan struct{} { return g.settled }

func TestGPUHoldHoldsOnlyResumedGPUSeats(t *testing.T) {
	seats, err := computeseat.NewSeatHandler(computeseat.SeatConfig{Config: subsystem.ActionConfig(testConfig(t).Action)})
	if err != nil {
		t.Fatal(err)
	}
	gate := fakeGate{settled: make(chan struct{})}
	hold := gpuHold{SeatHandler: seats, gate: gate}
	spec := domain.Spec{Kind: domain.KindRunSeat, Payload: json.RawMessage(`{}`)}
	if err := hold.ValidateResumed(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "run seat requires") {
		t.Fatalf("a CPU seat is validated at once: %v", err)
	}
	spec.Resources.GPUCount = 1
	done := make(chan error, 1)
	go func() { done <- hold.ValidateResumed(context.Background(), spec) }()
	select {
	case err := <-done:
		t.Fatalf("a resumed GPU seat did not wait for the gate: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.settled)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "run seat requires") {
			t.Fatalf("validated once settled: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the resumed GPU seat still waits once the gate settled")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (gpuHold{SeatHandler: seats, gate: fakeGate{settled: make(chan struct{})}}).ValidateResumed(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled wait: %v", err)
	}
}

func TestRelayedServeMountWaitsForTheRelay(t *testing.T) {
	config := testConfig(t)
	config.Action.ServeSeats, config.Relayed = true, true
	plane, err := Build(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close()
	digest := sha256.Sum256([]byte("ticket"))
	scratch, _ := filepath.Abs(config.Action.ActionScratch)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = plane.ServeMounts.MountServe(ctx, runseat.ServeMount{SeatID: "seat-1", AttemptID: "attempt-1",
		TicketSHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Hour),
		Socket: filepath.Join(runseat.ServeSocketDirectory(scratch), "seat-1.sock")})
	if !errors.Is(err, roomworkloads.ErrRelayPending) || !errors.Is(err, context.DeadlineExceeded) || time.Since(started) < 250*time.Millisecond {
		t.Fatalf("the mount did not wait for the relay: %v after %s", err, time.Since(started))
	}
}
