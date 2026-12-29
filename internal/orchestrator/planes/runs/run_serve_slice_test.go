//go:build unix

package runs

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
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

func TestServeSeatPayloadCarriesItsShard(t *testing.T) {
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
			Capabilities: []string{runseat.Capability, runseat.StreamsCapability, runseat.ServeCapability}, Total: capacity, Available: capacity,
			ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Serve: true},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	artifact := fmt.Sprintf("%064d", 0)
	offer := func(id string, shard *runcontrol.OfferShard) *runcontrol.SeatOffer {
		return &runcontrol.SeatOffer{Header: runcontrol.Header{Type: "seat_offer", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "m_" + id},
			RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "serve", Lifetime: "session", Runtime: "oci", TrustLevel: "verified",
			Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30},
			Slots:     []runcontrol.OfferSlot{{Slot: "serve", Package: "@beam/predict-transformers", Version: "0.2.6", ArtifactSHA256: artifact}},
			Seats: []runcontrol.OfferSeat{{SeatID: "seat_" + id, ExecutionID: "exe_" + id, AttemptID: "att_" + id, Attempt: 1,
				ServeTicket: &runcontrol.ServeTicket{TicketID: "stk_" + id, SHA256: strings.Repeat("a", 64), ExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)},
				Shard:       shard}},
			Serve: &runcontrol.SeatOfferServe{Protocol: runcontrol.ServeProgramProtocol, Slot: "serve", PredictSHA256: strings.Repeat("b", 64),
				Model: runcontrol.ServedModel{Source: "huggingface", Repo: "org/model", Revision: strings.Repeat("c", 40), Format: "safetensors",
					Files: []runcontrol.ServedModelFile{{Path: "model.safetensors", SizeBytes: 1}}}},
			Streams: &runcontrol.SeatOfferStreams{EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k"},
				Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "serve", To: "serve"}}}}
	}
	for name, shard := range map[string]*runcontrol.OfferShard{
		"sharded":   {Shard: 1, Range: [2]int64{14, 28}, Bytes: 2 << 30, KVBytes: 14 * 512 * 4096},
		"unsharded": nil,
	} {
		t.Run(name, func(t *testing.T) {
			offered := offer(name, shard)
			seats, err := run.provisionSeats(offered, now.Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			start := &runcontrol.SeatStart{SeatID: offered.Seats[0].SeatID, Role: "serve", Lifetime: "session", Backend: "external-workers",
				Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: offered.Seats[0].AttemptID},
				Slots: []runcontrol.SeatSlot{{Slot: "serve", Package: "@beam/predict-transformers", Version: "0.2.6", ArtifactSHA256: artifact,
					Descriptor: runcontrol.SeatRunDescriptor{Sandbox: contracts.ActionSandbox{Runtime: "oci"}}}}}
			start.RunID = offered.RunID
			payload, code, detail := run.seatPayload(start, *seats[0])
			if code != "" {
				t.Fatalf("seat payload refused %s: %s", code, detail)
			}
			if payload.Serve == nil {
				t.Fatal("no serve block")
			}
			if (shard == nil) != (payload.Serve.Shard == nil) || (shard != nil && *payload.Serve.Shard != *shard) {
				t.Fatalf("serve block shard %+v, want the offer seat's %+v", payload.Serve.Shard, shard)
			}
		})
	}
}
