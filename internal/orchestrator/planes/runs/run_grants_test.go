//go:build unix

package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	grantRepo     = "acme-labs/secret-classifier"
	grantRevision = "4c8e1f2a3b5d6e7f8091a2b3c4d5e6f708192a3b"
	grantPath     = "acme-secret-weights.safetensors"
)

var (
	grantCapabilities = []string{runseat.Capability, runseat.ServeCapability, runseat.ServeGrantCapability}
	plainCapabilities = []string{runseat.Capability, runseat.ServeCapability}
)

func grantConnectors(t *testing.T, now time.Time, capabilities map[string][]string) (*ActionConnector, *RunConnector, *seatDispatches) {
	t.Helper()
	workers := streamWorkers(t, now, capabilities)
	transport := &seatDispatches{}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, transport, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Serve: true, NoServeHeads: true,
		ServeHubOrigins: []string{"https://hub.example.com"}, CapacityCeiling: DefaultCapacityCeiling()}
	a, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	tasks.RegisterSink(dispatch.SourceRun, run)
	a.AttachRunConnector(run)
	a.sharedAccepted.Store(true)
	return a, run, transport
}

func grantOffer(id string) *runcontrol.SeatOffer {
	offer := serveOffer(id, 256<<20)
	offer.Resources.ScratchBytes = 256 << 20
	offer.Slots = []runcontrol.OfferSlot{{Slot: "serve", Package: "@beam/predict-transformers", Version: "0.2.18", ArtifactSHA256: strings.Repeat("5", 64)}}
	offer.Serve = &runcontrol.SeatOfferServe{Protocol: runcontrol.ServeProgramProtocol, Slot: "serve", PredictSHA256: strings.Repeat("7", 64),
		HubAccess: runcontrol.ServeHubAccessGrant, Model: runcontrol.ServedModel{Source: "beam-hub", Endpoint: "https://hub.example.com",
			Repo: grantRepo, Revision: grantRevision, Format: "transformers",
			Files: []runcontrol.ServedModelFile{{Path: grantPath, SizeBytes: 1024, SHA256: strings.Repeat("4", 64)}}}}
	offer.Seats[0].ServeTicket = &runcontrol.ServeTicket{TicketID: "stk_" + id, SHA256: strings.Repeat("6", 64),
		ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)}
	return offer
}

func roomFeatures(summary *actionrun.CapacitySummary) map[string][]string {
	features := map[string][]string{}
	for _, room := range summary.Rooms {
		features[room.WorkerID] = room.Features
	}
	return features
}

func TestCapabilityAdvertisesServeGrants(t *testing.T) {
	now := time.Now().UTC()
	a, _, _ := grantConnectors(t, now, map[string][]string{"grant": grantCapabilities, "plain": plainCapabilities})
	summary := a.capabilityReport(now)
	if _, err := actionrun.Encode(summary); err != nil {
		t.Fatalf("summary capability contract: %v", err)
	}
	rooms := roomFeatures(summary.Capacity)
	if !slices.Contains(summary.Features, actionrun.FeatureRunServeGrant) ||
		!slices.Contains(rooms["grant"], actionrun.WorkerFeatureRunServeGrant) || slices.Contains(rooms["plain"], actionrun.WorkerFeatureRunServeGrant) {
		t.Fatalf("summary features %v, rooms %v", summary.Features, rooms)
	}
	legacy := a.capability(now)
	if _, err := actionrun.Encode(legacy); err != nil {
		t.Fatalf("legacy capability contract: %v", err)
	}
	for _, worker := range legacy.Workers {
		if listed := slices.Contains(worker.Features, actionrun.WorkerFeatureRunServeGrant); listed != (worker.WorkerID == "grant") {
			t.Fatalf("Worker %s lists %v", worker.WorkerID, worker.Features)
		}
	}

	a.grantOff, a.grantOffAt = true, time.Now()
	dropped := a.capabilityReport(now)
	if _, err := actionrun.Encode(dropped); err != nil {
		t.Fatalf("capability without grants: %v", err)
	}
	if slices.Contains(dropped.Features, actionrun.FeatureRunServeGrant) ||
		slices.Contains(roomFeatures(dropped.Capacity)["grant"], actionrun.WorkerFeatureRunServeGrant) {
		t.Fatalf("grants refused by AR, still advertised: %v %v", dropped.Features, roomFeatures(dropped.Capacity))
	}
	a.grantOffAt = time.Now().Add(-legacyRetry)
	if !slices.Contains(a.capabilityReport(now).Features, actionrun.FeatureRunServeGrant) {
		t.Fatal("grants not tried again after legacyRetry")
	}

	plain, _, _ := grantConnectors(t, now, map[string][]string{"plain": plainCapabilities})
	if features := plain.capabilityReport(now).Features; slices.Contains(features, actionrun.FeatureRunServeGrant) {
		t.Fatalf("run.serve.grant advertised without a Worker reading grants: %v", features)
	}
}

func TestGrantSeatGoesToAWorkerReadingGrants(t *testing.T) {

	output := captureLog(t)

	now := time.Now().UTC()
	_, plain, _ := grantConnectors(t, now, map[string][]string{"plain": plainCapabilities})
	if _, err := plain.provisionSeats(grantOffer("nowhere"), now.Add(time.Minute)); err == nil {
		t.Fatal("a grant seat was placed on a Worker that does not read grants")
	}

	_, run, transport := grantConnectors(t, now, map[string][]string{"grant": grantCapabilities, "plain": plainCapabilities})
	offer := grantOffer("one")
	seats, err := run.provisionSeats(offer, now.Add(time.Minute))
	if err != nil || len(seats) != 1 || seats[0].workerID != "grant" {
		t.Fatalf("grant seat placed on %v: %v", seats, err)
	}
	slot := offer.Slots[0]
	start := &runcontrol.SeatStart{SeatID: offer.Seats[0].SeatID, Role: offer.Role, Lifetime: "session", Backend: "external-workers",
		Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: offer.Seats[0].AttemptID}, KeyID: run.keyID,
		Slots: []runcontrol.SeatSlot{{Slot: slot.Slot, Package: slot.Package, Version: slot.Version, ArtifactSHA256: slot.ArtifactSHA256,
			Descriptor: runcontrol.SeatRunDescriptor{Sandbox: contracts.ActionSandbox{Runtime: "oci"}}}},
		Resources:      offer.Resources,
		LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)}
	start.RunID = offer.RunID
	if ack := run.handleSeatStart(t.Context(), start); !ack.Accepted {
		t.Fatalf("seat_start refused: %+v", ack.Error)
	}
	if len(transport.offered) != 1 {
		t.Fatalf("%d workloads dispatched, want 1", len(transport.offered))
	}
	spec := transport.offered[0]
	var payload runseat.Seat
	if err := json.Unmarshal(spec.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.RequiredCapabilities, runseat.ServeGrantCapability) || payload.Serve == nil || !payload.Serve.Granted() {
		t.Fatalf("workload requires %v, serve block %+v", spec.RequiredCapabilities, payload.Serve)
	}
	for _, secret := range []string{grantRepo, grantRevision, grantPath, "acme-labs--secret-classifier"} {
		if strings.Contains(output.String(), secret) {
			t.Fatalf("the orchestrator logged %q:\n%s", secret, output.String())
		}
	}
}
