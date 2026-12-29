//go:build unix

package runs

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var (
	modelsGrantCapabilities = []string{runseat.Capability, runseat.ModelsGrantCapability}
	seatCapabilities        = []string{runseat.Capability}
)

func modelsGrantOffer(id string) *runcontrol.SeatOffer {
	return &runcontrol.SeatOffer{RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "train", Lifetime: "task",
		Runtime: "oci", TrustLevel: "verified", HubAccess: runcontrol.ModelHubAccessGrant,
		Slots:     []runcontrol.OfferSlot{{Slot: "train", Package: "@beam/fine-tune", Version: "1.0.0", ArtifactSHA256: strings.Repeat("5", 64)}},
		Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 256 << 20, ScratchBytes: 256 << 20},
		Seats:     []runcontrol.OfferSeat{{SeatID: "s0-" + id, ExecutionID: "x-s0-" + id, AttemptID: "s0-" + id + "-a1", Attempt: 1}}}
}

func modelsGrantStart(run *RunConnector, offer *runcontrol.SeatOffer, now time.Time) *runcontrol.SeatStart {
	slot := offer.Slots[0]
	start := &runcontrol.SeatStart{SeatID: offer.Seats[0].SeatID, Role: offer.Role, Lifetime: "task", Backend: "external-workers",
		Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: offer.Seats[0].AttemptID}, KeyID: run.keyID,
		Slots: []runcontrol.SeatSlot{{Slot: slot.Slot, Package: slot.Package, Version: slot.Version, ArtifactSHA256: slot.ArtifactSHA256,
			Descriptor: runcontrol.SeatRunDescriptor{Sandbox: contracts.ActionSandbox{Runtime: "oci"}},
			Models: map[string]runcontrol.BoundModel{"baseModel": {Source: "beam-hub", Endpoint: "https://hub.example.com", Repo: "acme/gated",
				Revision: strings.Repeat("a", 40), Format: "transformers", HubAccess: runcontrol.ModelHubAccessGrant,
				Files: []runcontrol.ServedModelFile{{Path: "model.safetensors", SizeBytes: 1024, SHA256: strings.Repeat("4", 64)}}}}}},
		Resources:      offer.Resources,
		LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)}
	start.RunID = offer.RunID
	return start
}

func TestCapabilityAdvertisesModelsGrants(t *testing.T) {
	now := time.Now().UTC()
	a, _, _ := grantConnectors(t, now, map[string][]string{"gated": modelsGrantCapabilities, "plain": seatCapabilities})
	summary := a.capabilityReport(now)
	if _, err := actionrun.Encode(summary); err != nil {
		t.Fatalf("summary capability contract: %v", err)
	}
	rooms := roomFeatures(summary.Capacity)
	if !slices.Contains(summary.Features, actionrun.FeatureRunModelsGrant) ||
		!slices.Contains(rooms["gated"], actionrun.WorkerFeatureRunModelsGrant) || slices.Contains(rooms["plain"], actionrun.WorkerFeatureRunModelsGrant) {
		t.Fatalf("summary features %v, rooms %v", summary.Features, rooms)
	}
	legacy := a.capability(now)
	if _, err := actionrun.Encode(legacy); err != nil {
		t.Fatalf("legacy capability contract: %v", err)
	}
	for _, worker := range legacy.Workers {
		if listed := slices.Contains(worker.Features, actionrun.WorkerFeatureRunModelsGrant); listed != (worker.WorkerID == "gated") {
			t.Fatalf("Worker %s lists %v", worker.WorkerID, worker.Features)
		}
	}
	a.modelsGrantOff, a.modelsGrantOffAt = true, time.Now()
	dropped := a.capabilityReport(now)
	if _, err := actionrun.Encode(dropped); err != nil {
		t.Fatalf("capability without run grants: %v", err)
	}
	if slices.Contains(dropped.Features, actionrun.FeatureRunModelsGrant) ||
		slices.Contains(roomFeatures(dropped.Capacity)["gated"], actionrun.WorkerFeatureRunModelsGrant) {
		t.Fatalf("run grants refused by AR, still advertised: %v %v", dropped.Features, roomFeatures(dropped.Capacity))
	}
	a.modelsGrantOffAt = time.Now().Add(-legacyRetry)
	if !slices.Contains(a.capabilityReport(now).Features, actionrun.FeatureRunModelsGrant) {
		t.Fatal("run grants not tried again after legacyRetry")
	}
	plain, _, _ := grantConnectors(t, now, map[string][]string{"plain": seatCapabilities})
	if features := plain.capabilityReport(now).Features; slices.Contains(features, actionrun.FeatureRunModelsGrant) {
		t.Fatalf("run.models.grant advertised without a Worker reading run grants: %v", features)
	}
}

func TestModelsGrantSeatAndRelay(t *testing.T) {
	now := time.Now().UTC()
	_, plain, _ := grantConnectors(t, now, map[string][]string{"plain": seatCapabilities})
	if _, err := plain.provisionSeats(modelsGrantOffer("nowhere"), now.Add(time.Minute)); err == nil {
		t.Fatal("a run grant seat was placed on a Worker that does not read run grants")
	}
	_, run, transport := grantConnectors(t, now, map[string][]string{"gated": modelsGrantCapabilities, "plain": seatCapabilities})
	offer := modelsGrantOffer("one")
	seats, err := run.provisionSeats(offer, now.Add(time.Minute))
	if err != nil || len(seats) != 1 || seats[0].workerID != "gated" {
		t.Fatalf("run grant seat placed on %v: %v", seats, err)
	}
	if ack := run.handleSeatStart(t.Context(), modelsGrantStart(run, offer, now)); !ack.Accepted {
		t.Fatalf("seat_start refused: %+v", ack.Error)
	}
	if len(transport.offered) != 1 || !slices.Contains(transport.offered[0].RequiredCapabilities, runseat.ModelsGrantCapability) {
		t.Fatalf("seat workloads %+v", transport.offered)
	}

	retry := modelsGrantRetry
	modelsGrantRetry = 10 * time.Millisecond
	t.Cleanup(func() { modelsGrantRetry = retry })
	const publicKey = "E75P6uryBMf9M1j8nAByGIHRdCeBKCJ+xnTzf3/pe20="
	var asked atomic.Int32
	run.requester = func(_ context.Context, messageType string, message any) (any, error) {
		request := message.(runcontrol.ModelsGrant)
		if messageType != "models_grant" || request.PublicKey != publicKey || request.AttemptID != offer.Seats[0].AttemptID {
			t.Errorf("asked AR %s %+v", messageType, message)
		}
		ack := &runcontrol.ModelsGrantAck{AckHeader: runcontrol.AckHeader{Type: "models_grant_ack", AckedMessageID: &request.MessageID}, SeatID: &request.SeatID}
		if asked.Add(1) == 1 {
			detail := "the Beam Hub did not answer"
			ack.Error = &runcontrol.Failure{Code: runcontrol.AckGrantUnavailable, Detail: &detail}
			return ack, nil
		}
		ack.Accepted = true
		ack.Grant = &runcontrol.SealedRunGrant{Sealed: strings.Repeat("Q", 84), ExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}
		return ack, nil
	}
	run.handleEvent(offer.RunID, offer.Seats[0].SeatID, runseat.Event{Seq: 1, Kind: runseat.EventModelsGrant,
		At: timestamp(now), ModelsGrant: &runseat.ModelsGrantRequest{PublicKey: publicKey}})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		transport.mu.Lock()
		specs := slices.Clone(transport.offered)
		transport.mu.Unlock()
		for _, spec := range specs {
			if spec.Kind != domain.KindRunSignal {
				continue
			}
			var signal runseat.Signal
			if err := json.Unmarshal(spec.Payload, &signal); err != nil {
				t.Fatal(err)
			}
			answer := signal.Message.ModelsGrant
			if signal.Message.Type != runseat.MessageModelsGrant || answer == nil || answer.PublicKey != publicKey ||
				answer.Sealed != strings.Repeat("Q", 84) || answer.Refusal != nil || asked.Load() != 2 {
				t.Fatalf("signal %+v after %d requests", signal.Message, asked.Load())
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no models_grant signal")
}
