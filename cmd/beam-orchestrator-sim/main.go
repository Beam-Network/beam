package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/planes/rooms"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	tunneladapter "github.com/Beam-Network/beam/internal/workload/adapters/tunnel"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
	"github.com/nats-io/nats.go"
)

const orchestratorID = "orchestrator-demo"

func main() {
	var natsURL string
	var noColor bool
	flag.StringVar(&natsURL, "nats-url", "", "existing JetStream NATS URL; empty starts a local nats-server")
	flag.BoolVar(&noColor, "no-color", false, "disable ANSI colors")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cleanup := func() {}
	if natsURL == "" {
		var err error
		natsURL, cleanup, err = startNATSServer(ctx)
		if err != nil {
			fatal(err)
		}
	}
	defer cleanup()

	orchestratorRegistry, err := demoRegistry()
	if err != nil {
		fatal(err)
	}
	control := &simulatedWorkers{specs: make(map[string]domain.Spec)}
	orchestrator, err := dispatch.NewService(dispatch.Config{OrchestratorID: orchestratorID}, orchestratorRegistry, control, dispatch.NewMemoryStore())
	if err != nil {
		fatal(err)
	}
	control.orchestrator = orchestrator

	configs := demoNATSConfigs(natsURL)
	if err := runDemo(ctx, orchestrator, configs, noColor); err != nil {
		fatal(err)
	}
}

func runDemo(ctx context.Context, orchestrator *dispatch.Service, configs []session.NATSConfig, noColor bool) error {
	authority, err := nats.Connect(configs[0].URL, nats.Name("beam-orchestrator-demo-authorities"))
	if err != nil {
		return err
	}
	defer authority.Close()
	if err := installAuthorities(authority, configs, noColor); err != nil {
		return err
	}

	runners := make([]interface{ Run(context.Context) error }, 0, 1)
	tunnel, err := rooms.NewTunnelConnector(configs[0], orchestrator)
	if err != nil {
		return err
	}
	runners = append(runners, tunnel)
	sessionErrors := make(chan error, len(runners))
	demoContext, cancel := context.WithCancel(ctx)
	defer cancel()
	for index, runner := range runners {
		go func(name string, current interface{ Run(context.Context) error }) {
			if err := current.Run(demoContext); err != nil && demoContext.Err() == nil {
				sessionErrors <- fmt.Errorf("%s connector: %w", name, err)
			}
		}(configs[index].Name, runner)
	}

	events, unsubscribe := orchestrator.Subscribe(128)
	defer unsubscribe()
	fmt.Printf("\n%s\n", color(noColor, "1;36", "BEAM ORCHESTRATOR — 1 NATS connector, 1 workload, 1 Worker"))
	fmt.Printf("NATS: %s\n\n", configs[0].URL)
	go renderEvents(events, noColor)

	jetstream, err := authority.JetStream()
	if err != nil {
		return err
	}
	if err := waitForConsumers(ctx, jetstream, configs, sessionErrors); err != nil {
		return err
	}
	if err := publishDemoTasks(jetstream, configs); err != nil {
		return err
	}

	deadline := time.NewTimer(12 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-sessionErrors:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("demo timed out waiting for the upstream acknowledgement")
		case <-ticker.C:
			records := orchestrator.Records()
			if len(records) != 1 {
				continue
			}
			complete := true
			for _, record := range records {
				complete = complete && record.State == dispatch.StateCompleted && record.UpstreamDelivered
			}
			if complete {
				time.Sleep(150 * time.Millisecond)
				renderSummary(records, noColor)
				return nil
			}
		}
	}
}

func demoNATSConfigs(url string) []session.NATSConfig {
	return []session.NATSConfig{
		{URL: url, Name: "tunnel-connector", Stream: "DEMO_TUNNEL_TASKS", TaskSubject: "demo.tunnel.tasks",
			ResultSubject: "demo.tunnel.results", Durable: "demo-tunnel", EnsureStream: true},
	}
}

func demoRegistry() (*registry.Registry, error) {
	now := time.Now().UTC()
	orchestratorRegistry, err := registry.New(orchestratordomain.Orchestrator{OrchestratorID: orchestratorID, Hotkey: "demo-hotkey", Status: "active", CreatedAt: now})
	if err != nil {
		return nil, err
	}
	workers := []struct {
		workerID   string
		capability string
	}{
		{"worker-tunnel", "tunnel.http"},
	}
	for _, worker := range workers {
		nodeID := "node-" + worker.workerID
		if err := orchestratorRegistry.Join(orchestratordomain.Membership{OrchestratorID: orchestratorID, WorkerID: worker.workerID,
			NodeID: nodeID, Status: "active", JoinedAt: now}, now); err != nil {
			return nil, err
		}
		if err := orchestratorRegistry.UpdateObservation(orchestratordomain.WorkerObservation{WorkerID: worker.workerID,
			NodeID: nodeID, Status: "active", Capabilities: []string{worker.capability}, ObservedAt: now,
			Available: domain.Resources{CPUMillis: 4000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30,
				BandwidthMbps: 1000, Connections: 100, Streams: 100}}, now); err != nil {
			return nil, err
		}
	}
	return orchestratorRegistry, nil
}

type simulatedWorkers struct {
	mu           sync.Mutex
	orchestrator *dispatch.Service
	specs        map[string]domain.Spec
}

func (s *simulatedWorkers) Connected(string) bool { return true }

func (s *simulatedWorkers) Offer(_ context.Context, _ string, spec domain.Spec) (runtime.Decision, error) {
	time.Sleep(120 * time.Millisecond)
	s.mu.Lock()
	s.specs[spec.Key()] = spec
	s.mu.Unlock()
	return runtime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}

func (s *simulatedWorkers) Commit(_ context.Context, workerID string, commit domain.Commit) error {
	s.mu.Lock()
	spec := s.specs[commit.Key()]
	s.mu.Unlock()
	go func() {
		time.Sleep(250 * time.Millisecond)
		_ = s.orchestrator.HandleProgress(workerID, domain.Progress{WorkloadID: commit.WorkloadID, AttemptID: commit.AttemptID,
			State: domain.StateRunning, Outputs: map[string]string{"phase": "executing"}, ObservedAt: time.Now().UTC()})
		time.Sleep(450 * time.Millisecond)
		outputs := map[string]string{"kind": string(spec.Kind), "receipt": "signed-demo-receipt"}
		if spec.Kind == domain.KindTransferMultipart {
			outputs["sha256"] = "demo-sha256"
		}
		_ = s.orchestrator.HandleResult(context.Background(), domain.Result{WorkloadID: commit.WorkloadID,
			AttemptID: commit.AttemptID, State: domain.StateCompleted, BytesProcessed: 8 << 20,
			Outputs: outputs, StartedAt: time.Now().Add(-time.Second).UTC(), CompletedAt: time.Now().UTC()})
	}()
	return nil
}

func (s *simulatedWorkers) Cancel(context.Context, string, string, string) error { return nil }
func (s *simulatedWorkers) UpsertCircuit(context.Context, circuit.Plan) error    { return nil }
func (s *simulatedWorkers) RevokeCircuit(context.Context, circuit.Revocation) error {
	return nil
}

func installAuthorities(connection *nats.Conn, configs []session.NATSConfig, noColor bool) error {
	for index, authority := range []string{"Tunnel"} {
		subject := configs[index].ResultSubject
		name := authority
		if _, err := connection.Subscribe(subject, func(message *nats.Msg) {
			fmt.Printf("%s %s a acquitté le résultat\n", color(noColor, "36", "↳"), name)
			_ = message.Respond([]byte(`{"acknowledged":true}`))
		}); err != nil {
			return err
		}
	}
	return connection.Flush()
}

func waitForConsumers(ctx context.Context, jetstream nats.JetStreamContext, configs []session.NATSConfig, failures <-chan error) error {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		ready := true
		for _, config := range configs {
			if _, err := jetstream.ConsumerInfo(config.Stream, config.Durable); err != nil {
				ready = false
				break
			}
		}
		if ready {
			return nil
		}
		select {
		case err := <-failures:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("NATS connectors did not create their durable consumers")
		case <-ticker.C:
		}
	}
}

func publishDemoTasks(jetstream nats.JetStreamContext, configs []session.NATSConfig) error {
	now := time.Now().UTC()
	messages := []any{
		rooms.TunnelMessage{EventID: "tunnel-event-1", Type: "tunnel_assignment", Assignment: &tunneladapter.Assignment{
			AssignmentID: "assignment-1", TunnelID: "tunnel-9", Protocol: "http", Capabilities: []string{"tunnel.http"},
			Target: "http://service.internal:8080", OfferExpiresAt: now.Add(time.Minute),
			Resources: domain.Resources{MemoryBytes: 16 << 20, BandwidthMbps: 10, Connections: 10}}},
	}
	for index, value := range messages {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err := jetstream.Publish(configs[index].TaskSubject, encoded); err != nil {
			return err
		}
	}
	return nil
}

func renderEvents(events <-chan dispatch.Event, noColor bool) {
	for event := range events {
		palette := map[dispatch.Source]string{
			dispatch.SourceBeamCore: "35", dispatch.SourceTunnel: "33",
		}
		fmt.Printf("%-12s %-11s %-17s %s\n", color(noColor, palette[event.Source], "["+string(event.Source)+"]"),
			color(noColor, stateColor(event.State), string(event.State)), fallback(event.WorkerID, "—"), event.Message)
	}
}

func renderSummary(records []dispatch.Record, noColor bool) {
	fmt.Printf("\n%s\n", color(noColor, "1;32", "✓ Le parcours est terminé et acquitté via NATS"))
	fmt.Println("SOURCE       WORKLOAD             WORKER             ÉTAT")
	for _, record := range records {
		fmt.Printf("%-12s %-20s %-18s %s\n", record.Source, record.Spec.WorkloadID, record.WorkerID,
			color(noColor, "32", string(record.State)))
	}
}

func stateColor(state dispatch.State) string {
	switch state {
	case dispatch.StateCompleted:
		return "32"
	case dispatch.StateRejected, dispatch.StateFailed, dispatch.StateCancelled:
		return "31"
	case dispatch.StateRunning:
		return "36"
	default:
		return "37"
	}
}

func color(disabled bool, code, value string) string {
	if disabled {
		return value
	}
	return "\x1b[" + code + "m" + value + "\x1b[0m"
}

func fallback(value, other string) string {
	if value == "" {
		return other
	}
	return value
}

func startNATSServer(ctx context.Context) (string, func(), error) {
	binary, err := exec.LookPath("nats-server")
	if err != nil {
		return "", nil, errors.New("nats-server is required for the local demo; install it or pass --nats-url")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	directory, err := os.MkdirTemp("", "beam-orchestrator-nats-*")
	if err != nil {
		return "", nil, err
	}
	command := exec.CommandContext(ctx, binary, "-js", "-a", "127.0.0.1", "-p", strconv.Itoa(port), "-sd", directory)
	if err := command.Start(); err != nil {
		_ = os.RemoveAll(directory)
		return "", nil, err
	}
	url := "nats://127.0.0.1:" + strconv.Itoa(port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		connection, connectErr := nats.Connect(url, nats.Timeout(100*time.Millisecond), nats.NoReconnect())
		if connectErr == nil {
			connection.Close()
			break
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			_ = os.RemoveAll(directory)
			return "", nil, fmt.Errorf("start local NATS: %w", connectErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = command.Process.Signal(os.Interrupt)
			_ = command.Wait()
			if filepath.Clean(directory) != "." && filepath.Dir(directory) == os.TempDir() {
				_ = os.RemoveAll(directory)
			}
		})
	}
	return url, cleanup, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "beam-orchestrator-sim:", err)
	os.Exit(1)
}
