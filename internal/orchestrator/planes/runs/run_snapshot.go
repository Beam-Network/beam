package runs

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type runPlaneState struct {
	Version    int                 `json:"version"`
	Epochs     map[string]int64    `json:"epochs,omitempty"`
	Outbox     []storedEntry       `json:"outbox,omitempty"`
	Seats      []storedSeat        `json:"seats,omitempty"`
	Sessions   []storedSession     `json:"sessions,omitempty"`
	Exchanges  []storedExchange    `json:"exchanges,omitempty"`
	ReadDirect map[string][]string `json:"read_direct,omitempty"`
	Routes     []storedRoute       `json:"relay_routes,omitempty"`
	Legs       []storedLeg         `json:"workspace_legs,omitempty"`
}

type storedAuthor struct {
	RunID     string `json:"run_id"`
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	WorkerID  string `json:"worker_id,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	PlanHash  string `json:"plan_hash"`
	Hotkey    string `json:"hotkey"`
	Epoch     int64  `json:"epoch"`
}

func authorOf(seat runSeat) storedAuthor {
	author := storedAuthor{RunID: seat.runID, SeatID: seat.seatID, AttemptID: seat.attemptID, WorkerID: seat.workerID, NodeID: seat.nodeID}
	if seat.start != nil {
		author.PlanHash, author.Hotkey, author.Epoch = seat.start.PlanHash, seat.start.Holder.Hotkey, seat.start.Epoch
	}
	return author
}

func (author storedAuthor) seat() runSeat {
	return runSeat{runID: author.RunID, seatID: author.SeatID, attemptID: author.AttemptID, workerID: author.WorkerID, nodeID: author.NodeID,
		start: &runcontrol.SeatStart{SeatID: author.SeatID, PlanHash: author.PlanHash, Epoch: author.Epoch,
			Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: author.Hotkey, AttemptID: author.AttemptID}}}
}

type storedEntry struct {
	ID            string                `json:"id"`
	Kind          string                `json:"kind"`
	SeatKey       string                `json:"seat_key"`
	Author        storedAuthor          `json:"author"`
	Discriminator string                `json:"discriminator"`
	Epoch         int64                 `json:"epoch"`
	Stale         bool                  `json:"stale,omitempty"`
	Solo          bool                  `json:"solo,omitempty"`
	NotAfter      time.Time             `json:"not_after"`
	Item          runcontrol.AppendItem `json:"item"`
}

type storedSeat struct {
	RunID          string                              `json:"run_id"`
	SeatID         string                              `json:"seat_id"`
	OfferID        string                              `json:"offer_id,omitempty"`
	GroupID        string                              `json:"group_id,omitempty"`
	Role           string                              `json:"role,omitempty"`
	Lifetime       string                              `json:"lifetime,omitempty"`
	Runtime        string                              `json:"runtime,omitempty"`
	TrustLevel     string                              `json:"trust_level,omitempty"`
	ExecutionID    string                              `json:"execution_id,omitempty"`
	AttemptID      string                              `json:"attempt_id"`
	Attempt        int64                               `json:"attempt,omitempty"`
	Rank           int64                               `json:"rank"`
	WorkerID       string                              `json:"worker_id"`
	NodeID         string                              `json:"node_id,omitempty"`
	Resources      runcontrol.ResourceRequest          `json:"resources"`
	Slots          []runcontrol.OfferSlot              `json:"slots,omitempty"`
	OfferExpiresAt time.Time                           `json:"offer_expires_at"`
	LeaseExpiresAt time.Time                           `json:"lease_expires_at"`
	WorkloadKey    string                              `json:"workload_key,omitempty"`
	Signals        int64                               `json:"signals,omitempty"`
	Invocations    map[string]string                   `json:"invocations,omitempty"`
	Handled        int64                               `json:"handled,omitempty"`
	Acked          int64                               `json:"acked,omitempty"`
	StopReason     string                              `json:"stop_reason,omitempty"`
	StopAt         time.Time                           `json:"stop_at"`
	Left           bool                                `json:"left,omitempty"`
	Serve          *runcontrol.SeatOfferServe          `json:"serve,omitempty"`
	Ticket         *runcontrol.ServeTicket             `json:"ticket,omitempty"`
	Shard          *runcontrol.OfferShard              `json:"shard,omitempty"`
	Head           bool                                `json:"head,omitempty"`
	Endpoints      map[string]*runcontrol.SeatEndpoint `json:"endpoints,omitempty"`
	RuntimeAcked   map[string]bool                     `json:"runtime_acked,omitempty"`
	OfferStreams   *runcontrol.SeatOfferStreams        `json:"offer_streams,omitempty"`
	Streams        *runcontrol.SeatStreams             `json:"streams,omitempty"`
	SpreadKey      string                              `json:"spread_key,omitempty"`
	ReportedClass  string                              `json:"reported_class,omitempty"`
	Produced       []storedProduced                    `json:"produced,omitempty"`
	Deliveries     []storedDelivery                    `json:"deliveries,omitempty"`
	SignedPast     map[string]int64                    `json:"signed_past,omitempty"`
}

type storedResult struct {
	InvocationID string             `json:"invocation_id,omitempty"`
	Occurrence   runcontrol.StepRef `json:"occurrence"`
	Part         runcontrol.Part    `json:"part"`
	Merge        bool               `json:"merge,omitempty"`
	NodeID       string             `json:"node_id,omitempty"`
}

func storedResultOf(result outputResult) storedResult {
	return storedResult{InvocationID: result.invocationID, Occurrence: result.occurrence, Part: result.part, Merge: result.merge, NodeID: result.nodeID}
}

func (stored storedResult) result() outputResult {
	return outputResult{invocationID: stored.InvocationID, occurrence: stored.Occurrence, part: stored.Part, merge: stored.Merge, nodeID: stored.NodeID}
}

type storedProduced struct {
	Result   storedResult              `json:"result"`
	Port     string                    `json:"port"`
	Shard    *int64                    `json:"shard,omitempty"`
	Artifact runcontrol.ArtifactDigest `json:"artifact"`
}

type storedDelivery struct {
	TransferID string       `json:"transfer_id"`
	Result     storedResult `json:"result"`
	Port       string       `json:"port"`
	Shard      *int64       `json:"shard,omitempty"`
}

func (r *RunConnector) snapshotLocked(store *runPlaneStore) (runPlaneState, writtenMarks) {
	marks := writtenMarks{entries: map[*runEntry]string{}, handled: map[*runSeat]int64{}, receipts: map[*exchangeSession]int64{}}
	state := runPlaneState{Version: runPlaneStateVersion, Epochs: maps.Clone(r.epochs)}
	for _, runID := range slices.Sorted(maps.Keys(r.outbox)) {
		for _, entry := range r.outbox[runID] {
			state.Outbox = append(state.Outbox, storedEntry{ID: entry.id, Kind: entry.kind, SeatKey: entry.seatKey, Author: authorOf(entry.seat),
				Discriminator: entry.discriminator, Epoch: entry.epoch, Stale: entry.stale, Solo: entry.solo,
				NotAfter: entry.notAfter, Item: entry.item})
			marks.entries[entry] = entry.item.BodyHash
		}
	}

	held := r.heldBackLocked()
	for _, key := range slices.Sorted(maps.Keys(r.seats)) {
		seat := r.seats[key]
		handled := seat.handled
		if first, ok := held[key]; ok {
			handled = min(handled, first-1)
		}
		handled = max(handled, seat.acked)
		marks.handled[seat] = handled
		stored := r.storedSeatLocked(seat, handled)
		stored.SignedPast = trimSignedLocked(seat, handled)
		state.Seats = append(state.Seats, stored)
	}
	r.snapshotSessionsLocked(store, &state, marks)
	return state, marks
}

func (r *RunConnector) heldBackLocked() map[string]int64 {
	held := map[string]int64{}
	note := func(key string, seq int64) {
		if first, ok := held[key]; seq > 0 && (!ok || seq < first) {
			held[key] = seq
		}
	}
	for key, seat := range r.seats {
		note(key, seat.handling)
	}
	for _, batch := range r.reports {
		for _, report := range batch.reports {
			note(runSeatKey(report.seat.runID, report.seat.seatID), report.seat.eventSeq)
		}
	}
	for _, batch := range r.receiptBatches {
		for seatID, first := range batch.firstEvent {
			note(runSeatKey(batch.runID, seatID), first)
		}
	}
	return held
}

func (r *RunConnector) storedSeatLocked(seat *runSeat, handled int64) storedSeat {
	key := runSeatKey(seat.runID, seat.seatID)
	stored := storedSeat{RunID: seat.runID, SeatID: seat.seatID, OfferID: seat.offerID, GroupID: seat.groupID, Role: seat.role,
		Lifetime: seat.lifetime, Runtime: seat.runtime, TrustLevel: seat.trustLevel, ExecutionID: seat.executionID, AttemptID: seat.attemptID,
		Attempt: seat.attempt, Rank: seat.rank, WorkerID: seat.workerID, NodeID: seat.nodeID, Resources: seat.resources,
		Slots: seat.slots, OfferExpiresAt: seat.offerExpiresAt, LeaseExpiresAt: seat.leaseExpiresAt, WorkloadKey: seat.workloadKey,
		Signals: seat.signals, Invocations: maps.Clone(seat.invocations), Handled: handled, Acked: seat.acked,
		StopReason: seat.stopReason, StopAt: seat.stopAt, Left: seat.left, Serve: seat.serve, Ticket: seat.ticket, Shard: seat.shard,
		Head: seat.head, RuntimeAcked: maps.Clone(seat.runtimeAcked), OfferStreams: seat.offerStreams, Streams: seat.streams,
		SpreadKey: seat.spreadKey, ReportedClass: seat.reportedClass}
	if len(seat.endpoints) > 0 {
		stored.Endpoints = map[string]*runcontrol.SeatEndpoint{}
		for protocol, endpoint := range seat.endpoints {
			copied := *endpoint
			stored.Endpoints[protocol] = &copied
		}
	}
	for _, produced := range r.produced[key] {
		stored.Produced = append(stored.Produced, storedProduced{Result: storedResultOf(produced.result), Port: produced.port,
			Shard: produced.shard, Artifact: produced.artifact})
	}
	for _, delivery := range r.deliveries[key] {
		stored.Deliveries = append(stored.Deliveries, storedDelivery{TransferID: delivery.transferID, Result: storedResultOf(delivery.result),
			Port: delivery.port, Shard: delivery.shard})
	}
	return stored
}

func (r *RunConnector) restoreLocked(state runPlaneState) {
	for runID, epoch := range state.Epochs {
		r.epochs[runID] = max(r.epochs[runID], epoch)
	}
	for _, stored := range state.Outbox {

		var body struct {
			Payload json.RawMessage `json:"payload"`
		}
		if decoded, err := base64.StdEncoding.DecodeString(stored.Item.BodyBase64); err == nil {
			_ = json.Unmarshal(decoded, &body)
		}
		entry := &runEntry{id: stored.ID, item: stored.Item, kind: stored.Kind, seatKey: stored.SeatKey, notAfter: stored.NotAfter,
			solo: stored.Solo, seat: stored.Author.seat(), discriminator: stored.Discriminator, payload: body.Payload,
			epoch: stored.Epoch, stale: stored.Stale, persisted: true}
		r.outbox[stored.Author.RunID] = append(r.outbox[stored.Author.RunID], entry)
	}
	pending := map[string]*runSeat{}
	for _, stored := range state.Seats {
		seat := stored.seat()
		key := runSeatKey(seat.runID, seat.seatID)
		if len(stored.Produced) > 0 {
			for _, produced := range stored.Produced {
				r.produced[key] = append(r.produced[key], workspaceProduced{result: produced.Result.result(), port: produced.Port,
					shard: produced.Shard, artifact: produced.Artifact})
			}
		}
		for _, delivery := range stored.Deliveries {
			r.deliveries[key] = append(r.deliveries[key], workspaceDelivery{transferID: delivery.TransferID, result: delivery.Result.result(),
				port: delivery.Port, shard: delivery.Shard})
		}
		if stored.WorkloadKey == "" {
			r.seats[key] = seat
			continue
		}
		pending[key] = seat
	}
	if r.store != nil {
		r.store.pending = pending
	}
	r.restoreSessionsLocked(state)
}

func (stored storedSeat) seat() *runSeat {
	seat := &runSeat{runID: stored.RunID, seatID: stored.SeatID, offerID: stored.OfferID, groupID: stored.GroupID, role: stored.Role,
		lifetime: stored.Lifetime, runtime: stored.Runtime, trustLevel: stored.TrustLevel, executionID: stored.ExecutionID,
		attemptID: stored.AttemptID, attempt: stored.Attempt, rank: stored.Rank, workerID: stored.WorkerID, nodeID: stored.NodeID,
		resources: stored.Resources, slots: stored.Slots, offerExpiresAt: stored.OfferExpiresAt, leaseExpiresAt: stored.LeaseExpiresAt,
		workloadKey: stored.WorkloadKey, signals: stored.Signals, invocations: stored.Invocations, handled: stored.Handled,
		acked: stored.Acked, persistedHandled: stored.Handled, stopReason: stored.StopReason, stopAt: stored.StopAt, left: stored.Left,
		serve: stored.Serve, ticket: stored.Ticket, shard: stored.Shard, head: stored.Head, endpoints: stored.Endpoints,
		runtimeAcked: stored.RuntimeAcked, offerStreams: stored.OfferStreams, streams: stored.Streams, spreadKey: stored.SpreadKey,
		reportedClass: stored.ReportedClass, signedPast: stored.SignedPast}
	if seat.invocations == nil {
		seat.invocations = map[string]string{}
	}
	return seat
}

type signalFloor struct {
	sequence, ackThrough int64
	invocations          map[string]string
}

func signalFloorKey(workloadID string) (string, bool) {
	return strings.CutPrefix(workloadID, "sig_")
}

func (floor *signalFloor) noteSignal(signal runseat.Signal) {
	floor.sequence = max(floor.sequence, signal.Sequence)
	floor.ackThrough = max(floor.ackThrough, signal.AckThrough)
	if signal.Message != nil && signal.Message.TaskInvoke != nil {
		if floor.invocations == nil {
			floor.invocations = map[string]string{}
		}
		floor.invocations[signal.Message.TaskInvoke.InvocationID] = signal.Message.TaskInvoke.MessageID
	}
}

func inboxCount(outputs map[string]string) int64 {
	count, _ := strconv.ParseInt(outputs[runseat.ProgressInbox], 10, 64)
	return count
}
