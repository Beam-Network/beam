//go:build unix

package runs

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	workloadruntime "github.com/Beam-Network/beam/internal/workload/runtime"
)

func regionWorkers(t *testing.T, now time.Time, workers map[string]struct {
	memory int64
	region string
}) *registry.Registry {
	t.Helper()
	listed, err := registry.New(orchestrator.Orchestrator{OrchestratorID: "orch", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	for id, worker := range workers {
		if err := listed.Join(orchestrator.Membership{OrchestratorID: "orch", WorkerID: id, NodeID: "node_" + id, Status: "active", JoinedAt: now}, now); err != nil {
			t.Fatal(err)
		}
		capacity := domain.Resources{CPUMillis: 16000, MemoryBytes: worker.memory, ScratchBytes: 1 << 34}
		if err := listed.UpdateObservation(orchestrator.WorkerObservation{WorkerID: id, NodeID: "node_" + id, Status: "active", Region: worker.region,
			Capabilities: []string{runseat.Capability, runseat.StreamsCapability}, Total: capacity, Available: capacity, ObservedAt: now}, now); err != nil {
			t.Fatal(err)
		}
	}
	return listed
}

func shardedOffer(id string, bytes []int64, same string) *runcontrol.SeatOffer {
	offer := &runcontrol.SeatOffer{Header: runcontrol.Header{Type: "seat_offer", SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: "m_" + id},
		RunID: "drun_" + id, OfferID: "offer_" + id, GroupID: "group_" + id, Role: "stage", Lifetime: "session", Runtime: "oci", TrustLevel: "verified",
		Resources: runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 1 << 30, ScratchBytes: 1 << 30},
		Slots:     []runcontrol.OfferSlot{{Slot: "stage", Package: "@beam/py-synthetic-stage", Version: "1.0.0", ArtifactSHA256: fmt.Sprintf("%064d", 0)}},
		Streams: &runcontrol.SeatOfferStreams{EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k"},
			Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage"}}}}
	start := int64(0)
	for index, size := range bytes {
		offer.Seats = append(offer.Seats, runcontrol.OfferSeat{SeatID: fmt.Sprintf("seat_%s_%d", id, index), ExecutionID: fmt.Sprintf("exe_%s_%d", id, index),
			AttemptID: fmt.Sprintf("att_%s_%d", id, index), Attempt: 1, Rank: int64(index),
			Shard: &runcontrol.OfferShard{Shard: int64(index), Range: [2]int64{start, start + 8}, Bytes: size}})
		start += 8
	}
	if same != "" {
		offer.Locality = &runcontrol.OfferLocality{Same: same}
	}
	return offer
}

func TestShardedOfferProvisionedWithLabels(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	const GiB = int64(1) << 30
	workers := regionWorkers(t, now, map[string]struct {
		memory int64
		region string
	}{
		"big-us": {32 * GiB, "us-east"}, "eu-a": {12 * GiB, "eu-west"}, "eu-b": {12 * GiB, "eu-west"}, "eu-c": {12 * GiB, "eu-west"},
	})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Site: "dc-1"},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	changes := 0
	run.capacityChanged = func() { changes++ }

	offer := shardedOffer("eu", []int64{10 * GiB, 10 * GiB, 10 * GiB}, "region")
	seats, err := run.provisionSeats(offer, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if changes != 1 {
		t.Fatalf("provisioning signalled %d capacity changes, want 1", changes)
	}
	for _, seat := range seats {
		if seat.workerID == "big-us" {
			t.Fatalf("seat %s left the wished region for %s", seat.seatID, seat.workerID)
		}
		if seat.resources.MemoryBytes != 11*GiB {
			t.Fatalf("seat %s gets %d bytes of memory, want its 10 GiB shard on top of 1 GiB", seat.seatID, seat.resources.MemoryBytes)
		}
	}
	provisioned := run.seatProvisioned(offer, seats)
	if _, err := runcontrol.Encode(provisioned); err != nil {
		t.Fatalf("seat_provisioned contract: %v", err)
	}
	for _, seat := range provisioned.Seats {
		if seat.Locality == nil || seat.Locality.Site != "dc-1" || seat.Locality.Region != "eu-west" {
			t.Fatalf("seat %s on %s has locality %+v", seat.SeatID, seat.WorkerID, seat.Locality)
		}
	}

	if _, err := run.provisionSeats(shardedOffer("huge", []int64{40 * GiB}, ""), now.Add(time.Minute)); err == nil {
		t.Fatal("a 40 GiB shard was provisioned")
	}

	more, err := run.provisionSeats(shardedOffer("fallback", []int64{20 * GiB}, "region"), now.Add(time.Minute))
	if err != nil || more[0].workerID != "big-us" {
		t.Fatalf("fallback placed %+v: %v", more, err)
	}
}

func TestCapabilityReportsLaneSeatCapacity(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	const GiB = int64(1) << 30
	workers := regionWorkers(t, now, map[string]struct {
		memory int64
		region string
	}{"lanes": {16 * GiB, "eu-west"}, "solo": {16 * GiB, "eu-west"}, "free": {16 * GiB, ""}})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	policy := ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}, Site: "dc-1"}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	action, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, policy, tasks, workers)
	if err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)

	lanes, err := run.provisionSeats(shardedOffer("lanes", []int64{2 * GiB, 2 * GiB}, ""), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	solo := shardedOffer("solo", []int64{0}, "")
	solo.Streams, solo.Seats[0].Shard = nil, nil
	soloSeats, err := run.provisionSeats(solo, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-action.changes:
	default:
		t.Fatal("provisioning asked for no capability report")
	}
	capability := action.capability(now)
	if _, err := actionrun.Encode(capability); err != nil {
		t.Fatalf("capability contract: %v", err)
	}
	listed := map[string]actionrun.WorkerCapability{}
	for _, worker := range capability.Workers {
		listed[worker.WorkerID] = worker
	}
	laneWorker := lanes[0].workerID
	if lanes[1].workerID != laneWorker {
		t.Fatalf("lane seats split over %s and %s", laneWorker, lanes[1].workerID)
	}
	held, ok := listed[laneWorker]
	if !ok || !held.LaneSeats || held.MemoryBytes != 10*GiB {
		t.Fatalf("Worker %s holding two 3 GiB lane seats: %+v (listed %t), want lane_seats with 10 GiB", laneWorker, held, ok)
	}
	if held.Site != "dc-1" || (laneWorker != "free" && held.Region != "eu-west") {
		t.Fatalf("Worker %s locality: site %q region %q", laneWorker, held.Site, held.Region)
	}
	if _, ok := listed[soloSeats[0].workerID]; ok {
		t.Fatalf("Worker %s holding a seat without lanes is listed", soloSeats[0].workerID)
	}
	if len(listed) != 2 {
		t.Fatalf("listed %v, want the lane Worker and the free one", listed)
	}

	run.handleSeatStop(t.Context(), &runcontrol.SeatStop{HostHeader: runcontrol.HostHeader{RunID: solo.RunID}, SeatID: solo.Seats[0].SeatID, Reason: "run_terminal"})
	select {
	case <-action.changes:
	default:
		t.Fatal("a seat leaving its Worker asked for no capability report")
	}
	freed := false
	for _, worker := range action.capability(now).Workers {
		freed = freed || (worker.WorkerID == soloSeats[0].workerID && !worker.LaneSeats)
	}
	if !freed {
		t.Fatalf("Worker %s is not listed free once its seat left", soloSeats[0].workerID)
	}
}

func TestShardsOfferVectorProvisioned(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "workload", "contracts", "runcontrol", "testdata", "run-orch-v1", "valid", "seat_offer-shards.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Subject string          `json:"subject"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	var offer runcontrol.SeatOffer
	decoder := json.NewDecoder(bytes.NewReader(vector.Payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&offer); err != nil {
		t.Fatal(err)
	}
	if offer.Locality == nil || offer.Locality.Same != "site" || offer.Seats[2].Shard == nil {
		t.Fatalf("the vector's offer carries no shards or wish: %+v", offer)
	}
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	const GiB = int64(1) << 30
	workers := regionWorkers(t, now, map[string]struct {
		memory int64
		region string
	}{"a": {8 * GiB, "eu-west"}, "b": {8 * GiB, "eu-west"}})
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, hybridCapabilityTransport{}, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified", "external"}, Site: "dc-1"},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	seats, err := run.provisionSeats(&offer, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for index, seat := range seats {
		if want := offer.Resources.MemoryBytes + offer.Seats[index].Shard.Bytes; seat.resources.MemoryBytes != want {
			t.Fatalf("seat %s gets %d bytes of memory, want %d", seat.seatID, seat.resources.MemoryBytes, want)
		}
	}
	for _, seat := range run.seatProvisioned(&offer, seats).Seats {
		if seat.Locality == nil || seat.Locality.Site != "dc-1" {
			t.Fatalf("seat %s has locality %+v", seat.SeatID, seat.Locality)
		}
	}
}

type seatDispatches struct {
	hybridCapabilityTransport
	mu      sync.Mutex
	offered []domain.Spec
}

func (d *seatDispatches) Offer(_ context.Context, _ string, spec domain.Spec) (workloadruntime.Decision, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.offered = append(d.offered, spec)
	return workloadruntime.Decision{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Accepted: true}, nil
}

func (d *seatDispatches) Commit(context.Context, string, domain.Commit) error { return nil }

func TestShardedSeatWorkloadHoldsItsUnits(t *testing.T) {
	now := time.Now().UTC()
	_, runKey, _ := ed25519.GenerateKey(rand.Reader)
	const MiB, GiB = int64(1) << 20, int64(1) << 30
	workers := regionWorkers(t, now, map[string]struct {
		memory int64
		region string
	}{"w": {2 * GiB, ""}})
	transport := &seatDispatches{}
	tasks, err := dispatch.NewService(dispatch.Config{OrchestratorID: "orch"}, workers, transport, dispatch.NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	run, err := NewRunConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		tasks, workers, gateCircuits{}, runKey)
	if err != nil {
		t.Fatal(err)
	}
	tasks.RegisterSink(dispatch.SourceRun, run)
	offer := func(id string) *runcontrol.SeatOffer {
		offered := shardedOffer(id, []int64{3 * GiB / 2}, "")
		offered.Resources.MemoryBytes = 256 * MiB
		return offered
	}
	first := offer("first")
	seats, err := run.provisionSeats(first, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := 256*MiB + 3*GiB/2
	if seats[0].resources.MemoryBytes != want {
		t.Fatalf("seat provisioned with %d bytes of memory, want %d", seats[0].resources.MemoryBytes, want)
	}
	slot := first.Slots[0]
	start := &runcontrol.SeatStart{SeatID: first.Seats[0].SeatID, Role: first.Role, Lifetime: "session", Backend: "external-workers",
		Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: first.Seats[0].AttemptID}, KeyID: run.keyID,
		Slots: []runcontrol.SeatSlot{{Slot: slot.Slot, Package: slot.Package, Version: slot.Version, ArtifactSHA256: slot.ArtifactSHA256,
			Descriptor: runcontrol.SeatRunDescriptor{Sandbox: contracts.ActionSandbox{Runtime: "oci"}}}},
		Resources:      runcontrol.ResourceRequest{CPUMillis: 1000, MemoryBytes: 256 * MiB, ScratchBytes: 1 << 30},
		LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339Nano)}
	start.RunID = first.RunID
	if ack := run.handleSeatStart(t.Context(), start); !ack.Accepted {
		t.Fatalf("seat_start refused: %+v", ack.Error)
	}
	if len(transport.offered) != 1 {
		t.Fatalf("%d workloads dispatched, want 1", len(transport.offered))
	}
	spec := transport.offered[0]
	if spec.Resources.MemoryBytes != want {
		t.Fatalf("the workload holds %d bytes of memory, want the role's %d and the shard's %d", spec.Resources.MemoryBytes, 256*MiB, 3*GiB/2)
	}
	var payload runseat.Seat
	if err := json.Unmarshal(spec.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.MemoryBytes != want {
		t.Fatalf("the seat's container gets %d bytes of memory, want %d", payload.MemoryBytes, want)
	}

	observation, _ := workers.Observation("w")
	observation.Available, observation.ObservedAt = observation.Total.SubFloor(spec.Resources), time.Now().Add(3*time.Second)
	if err := workers.UpdateObservation(observation, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := run.provisionSeats(offer("second"), now.Add(time.Minute)); err == nil {
		t.Fatal("a second 1.75 GiB seat was placed on the 2 GiB Worker running the first one")
	}
}
