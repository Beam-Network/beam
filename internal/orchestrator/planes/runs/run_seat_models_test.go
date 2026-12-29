//go:build unix

package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestSeatPayloadCarriesBoundModels(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	workers, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	capacity := domain.Resources{CPUMillis: 16000, MemoryBytes: 64 << 30, ScratchBytes: 1 << 34}
	for _, id := range []string{"w1", "w2"} {
		if err := workers.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: "node_" + id, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		if err := workers.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: "node_" + id, Status: "active",
			Capabilities: []string{runseat.Capability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	hubs := []string{"https://hub.example.com"}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, ServeHubOrigins: hubs},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	artifact := fmt.Sprintf("%064d", 0)
	model := runcontrol.BoundModel{Source: "beam-hub", Endpoint: hubs[0], Repo: "org/base", Revision: strings.Repeat("c", 40), Format: "transformers",
		Files: []runcontrol.ServedModelFile{{Path: "model.safetensors", SizeBytes: 1, SHA256: strings.Repeat("d", 64)}}}
	for name, models := range map[string]map[string]runcontrol.BoundModel{"bound": {"baseModel": model}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			offered := &runcontrol.SeatOffer{Header: runcontrol.Header{Type: "seat_offer", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "m_" + name},
				RunID: "drun_" + name, OfferID: "offer_" + name, GroupID: "group_" + name, Role: "train", Lifetime: "task", Runtime: "oci", TrustLevel: "verified",
				Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 1 << 30, ScratchBytes: 2 << 30},
				Slots:     []runcontrol.OfferSlot{{Slot: "train", Package: "@beam/trainer-llm-lora", Version: "0.2.0", ArtifactSHA256: artifact}},
				Seats:     []runcontrol.OfferSeat{{SeatID: "seat_" + name, ExecutionID: "exe_" + name, AttemptID: "att_" + name, Attempt: 1}}}
			seats, err := run.provisionSeats(offered, now.Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			start := &runcontrol.SeatStart{SeatID: offered.Seats[0].SeatID, Role: "train", Lifetime: "task", Backend: "external-workers",
				Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: offered.Seats[0].AttemptID},
				Slots: []runcontrol.SeatSlot{{Slot: "train", Package: "@beam/trainer-llm-lora", Version: "0.2.0", ArtifactSHA256: artifact,
					Descriptor: runcontrol.SeatRunDescriptor{Sandbox: contracts.ActionSandbox{Runtime: "oci"}}, Models: models}}}
			start.RunID = offered.RunID
			payload, code, detail := run.seatPayload(start, *seats[0])
			if code != "" {
				t.Fatalf("seat payload refused %s: %s", code, detail)
			}
			if got := payload.Slots[0].Models; len(got) != len(models) || (models != nil && got["baseModel"].Repo != "org/base") {
				t.Fatalf("slot models %+v, want %+v", got, models)
			}
			if wantHubs := models != nil; wantHubs != slices.Equal(payload.ModelHubOrigins, hubs) || (!wantHubs && payload.ModelHubOrigins != nil) {
				t.Fatalf("model Hub origins %v", payload.ModelHubOrigins)
			}
		})
	}
}
