package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

type relayTransport struct {
	hybridCapabilityTransport
	mu        sync.Mutex
	offered   []domain.Spec
	workers   []string
	cancelled []string
}

func (t *relayTransport) Offer(_ context.Context, workerID string, spec domain.Spec) (workloadruntime.Decision, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.offered = append(t.offered, spec)
	t.workers = append(t.workers, workerID)
	return workloadruntime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}

func (t *relayTransport) Commit(context.Context, string, domain.Commit) error { return nil }

func (t *relayTransport) Cancel(_ context.Context, _ string, workloadID, _ string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cancelled = append(t.cancelled, workloadID)
	return nil
}

func relayOffer(relayID string) *runcontrol.RelayOffer {
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	return &runcontrol.RelayOffer{Header: runcontrol.Header{Type: "relay_offer", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "rm_" + relayID},
		RunID: "drun_relay", RelayID: relayID, OfferExpiresAt: time.Now().Add(30 * time.Second).UTC().Format(time.RFC3339Nano), ExpiresAt: expires,
		Agents: []runcontrol.RelayAgent{
			{AgentID: "agent_a", Ticket: runcontrol.ServeTicket{TicketID: "rt-a", SHA256: tlsLikeDigest("a"), ExpiresAt: expires}},
			{AgentID: "agent_b", Ticket: runcontrol.ServeTicket{TicketID: "rt-b", SHA256: tlsLikeDigest("b"), ExpiresAt: expires}},
		}}
}

func tlsLikeDigest(letter string) string {
	value := ""
	for range 64 {
		value += letter
	}
	return value
}

func relayConnector(t *testing.T, capabilities map[string][]string) (*RunConnector, *relayTransport) {
	t.Helper()
	now := time.Now().UTC()
	workers := streamWorkers(t, now, capabilities)
	transport := &relayTransport{}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, transport, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	tasks.RegisterSink(dispatch.SourceRun, run)
	return run, transport
}

func TestCapabilityAdvertisesRunRelay(t *testing.T) {
	now := time.Now().UTC()
	for _, check := range []struct {
		workers map[string][]string
		want    bool
	}{
		{map[string][]string{"relay": {runseat.Capability, runseat.StreamsCapability, runseat.RelayCapability}}, true},
		{map[string][]string{"seats": {runseat.Capability, runseat.StreamsCapability}}, false},
	} {
		workers := streamWorkers(t, now, check.workers)
		tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		a, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}}, tasks, workers)
		if err != nil {
			t.Fatal(err)
		}
		a.AttachRunConnector(&RunConnector{})
		capability := a.capability(now)
		if _, err := actionrun.Encode(capability); err != nil {
			t.Fatalf("capability contract: %v", err)
		}
		if got := slices.Contains(capability.Features, actionrun.FeatureRunRelay); got != check.want {
			t.Fatalf("workers %v: run.relay advertised %v", check.workers, got)
		}
		for _, worker := range capability.Workers {
			if slices.Contains(worker.Features, actionrun.FeatureRunRelay) {
				t.Fatalf("Worker %s lists run.relay: an orchestrator feature only", worker.WorkerID)
			}
		}
	}
}

func TestRelayOfferRunsOneWorkloadAndTakesItsEndpoint(t *testing.T) {
	relayCapabilities := []string{runseat.Capability, runseat.RelayCapability}
	run, transport := relayConnector(t, map[string][]string{"worker_b": relayCapabilities, "worker_a": relayCapabilities, "seats": {runseat.Capability}})
	ctx := context.Background()
	run.handleRelayOffer(ctx, relayOffer("rl_one"))
	run.handleRelayOffer(ctx, relayOffer("rl_two"))
	if len(transport.offered) != 2 {
		t.Fatalf("%d relay workloads dispatched", len(transport.offered))
	}

	if !slices.Equal(transport.workers, []string{"worker_a", "worker_b"}) {
		t.Fatalf("relays placed on %v", transport.workers)
	}
	spec := transport.offered[0]
	var payload runseat.Relay
	if err := json.Unmarshal(spec.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if spec.Kind != domain.KindRunRelay || spec.Class != domain.ClassService || !slices.Equal(spec.RequiredCapabilities, []string{runseat.RelayCapability}) ||
		spec.Source.Reference != runseat.RelayReference("drun_relay", "rl_one") || payload.Validate(time.Now()) != nil ||
		payload.Agents[0].TicketSHA256 != tlsLikeDigest("a") || payload.Agents[1].AgentID != "agent_b" {
		t.Fatalf("relay workload %+v, payload %+v", spec, payload)
	}

	run.handleRelayOffer(ctx, relayOffer("rl_one"))
	if len(transport.offered) != 2 {
		t.Fatal("an offer of a running relay dispatched it again")
	}

	runtime := runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: "https://127.0.0.1:7443", TLSCertificateSHA256: tlsLikeDigest("c"),
		ExpiresAt: payload.ExpiresAt.UTC().Format(time.RFC3339Nano)}
	encoded, _ := json.Marshal(runtime)
	if err := run.tasks.HandleProgress(spec.Identity.WorkerID, domain.Progress{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID,
		Outputs: map[string]string{runseat.RelayProgressRuntime: string(encoded)}}); err != nil {
		t.Fatal(err)
	}
	run.mu.Lock()
	got := run.relays["rl_one"].runtime
	run.mu.Unlock()
	if got == nil || *got != runtime {
		t.Fatalf("relay runtime %+v", got)
	}

	run.handleRelayRelease(ctx, &runcontrol.RelayRelease{RunID: "drun_relay", RelayID: "rl_one"})
	if !slices.Contains(transport.cancelled, spec.WorkloadID) {
		t.Fatalf("relay_release cancelled %v", transport.cancelled)
	}
	if err := run.tasks.HandleResult(ctx, domain.Result{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, State: domain.StateCancelled,
		Outputs: map[string]string{runseat.RelayResultBytes: "4096"}, CompletedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	run.mu.Lock()
	_, kept := run.relays["rl_one"]
	run.mu.Unlock()
	if kept {
		t.Fatal("a relay whose workload ended is still kept")
	}

	run.mu.Lock()
	delete(run.relays, "rl_two")
	run.mu.Unlock()
	run.adoptRelays()
	run.mu.Lock()
	adopted := run.relays["rl_two"]
	run.mu.Unlock()
	if adopted == nil || adopted.workerID != "worker_b" || adopted.runID != "drun_relay" {
		t.Fatalf("adopted relay %+v", adopted)
	}
}

func TestRelayOfferWithoutARelayWorkerIsRefused(t *testing.T) {
	run, transport := relayConnector(t, map[string][]string{"seats": {runseat.Capability, runseat.StreamsCapability}})
	run.handleRelayOffer(context.Background(), relayOffer("rl_none"))
	if len(transport.offered) != 0 || len(run.relays) != 0 {
		t.Fatalf("a relay without a relay Worker was dispatched: %d workloads, %d relays", len(transport.offered), len(run.relays))
	}
}
