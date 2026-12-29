package runs

import (
	"cmp"
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var runAdoptGrace = 2 * time.Minute

func (r *RunConnector) adoptRecords() {
	if !r.writesAhead() {
		return
	}
	now := time.Now()
	records := r.tasks.Records()
	floors := map[string]*signalFloor{}
	type candidate struct {
		record  dispatch.Record
		payload runseat.Seat
	}
	candidates := map[string][]candidate{}
	for _, record := range records {
		if record.Source != dispatch.SourceRun {
			continue
		}
		if attemptID, ok := signalFloorKey(record.Spec.WorkloadID); ok && record.Spec.Kind == domain.KindRunSignal {
			var signal runseat.Signal
			if json.Unmarshal(record.Spec.Payload, &signal) == nil {
				if floors[attemptID] == nil {
					floors[attemptID] = &signalFloor{}
				}
				floors[attemptID].noteSignal(signal)
			}
			continue
		}
		if record.Spec.Kind != domain.KindRunSeat || (recordEnded(record) && (record.UpstreamDelivered || record.Result == nil)) {
			continue
		}
		var payload runseat.Seat
		if err := json.Unmarshal(record.Spec.Payload, &payload); err != nil || payload.RunID == "" || payload.SeatID == "" {
			log.Printf("run plane: seat record %s is unreadable; not adopted", record.WorkloadKey)
			continue
		}
		if !r.ownHotkey(payload.Hotkey) || payload.AttemptID != record.Spec.AttemptID {
			continue
		}
		key := runSeatKey(payload.RunID, payload.SeatID)
		candidates[key] = append(candidates[key], candidate{record, payload})
	}
	adopted := 0
	for key, listed := range candidates {

		r.mu.Lock()
		named := ""
		if stored := r.store.pending[key]; stored != nil {
			named = stored.attemptID
		} else if seat := r.seats[key]; seat != nil {
			named = seat.attemptID
		}
		r.mu.Unlock()
		chosen := -1
		for index, item := range listed {
			switch {
			case item.record.Spec.AttemptID == named:
				chosen = index
			case chosen >= 0 && listed[chosen].record.Spec.AttemptID == named:
			case chosen < 0 || (recordEnded(listed[chosen].record) && !recordEnded(item.record)) ||
				(recordEnded(listed[chosen].record) == recordEnded(item.record) && !item.record.CreatedAt.Before(listed[chosen].record.CreatedAt)):
				chosen = index
			}
		}
		pick := listed[chosen]
		floor := floors[pick.record.Spec.AttemptID]
		if floor == nil {
			floor = &signalFloor{}
		}
		if r.adoptSeat(pick.record, pick.payload, *floor, now) {
			adopted++
		}
	}
	r.mu.Lock()
	dropped := len(r.store.pending)
	for key := range r.store.pending {
		delete(r.produced, key)
		delete(r.deliveries, key)
	}
	r.store.pending = nil
	for _, seat := range r.seats {
		if seat.streams != nil && seat.start != nil {

			r.laneStreamsLocked(seat.streams)
		}
	}
	closing := map[string]bool{}
	for _, session := range r.sessions {
		if session.closing {
			closing[session.offer.Details.RunID] = true
		}
	}
	for _, session := range r.sessions {
		if session.pending && !closing[session.offer.Details.RunID] {
			session.pending = false
		}
	}
	r.mu.Unlock()
	links := r.adoptServeLinks(records, now)
	if adopted > 0 || links > 0 || dropped > 0 {
		log.Printf("run plane: %d seats and %d serve relays adopted from the dispatch records; %d stored seats had ended", adopted, links, dropped)
	}
}

func (r *RunConnector) adoptEffects(ctx context.Context) {
	if r.store == nil {
		return
	}
	r.mu.Lock()
	replay := r.store.replay
	r.store.replay = nil
	var announce []runSeat
	for _, key := range replay {
		for _, seat := range r.seats {
			if seat.workloadKey == key && len(seat.endpoints) > 0 {
				announce = append(announce, *seat)
			}
		}
	}
	var closing []string
	for workloadID, session := range r.sessions {
		if session.closing && !session.reclosing {
			session.reclosing = true
			closing = append(closing, workloadID)
		}
	}
	r.mu.Unlock()
	for _, key := range replay {
		if record, ok := r.tasks.Record(key); ok && record.Progress != nil && !recordEnded(record) {
			r.deliverProgress(ctx, record, *record.Progress, false)
		}
	}
	for _, seat := range announce {
		for protocol, endpoint := range seat.endpoints {
			if !seat.runtimeAcked[protocol] {
				r.announceRuntime(seat.runID, seat.seatID, seat.attemptID, *endpoint)
			}
		}
	}
	for _, workloadID := range closing {
		r.goSafe("exchange_close", func() { r.closeSession(ctx, workloadID, "closing when the plane was rebuilt", true) })
	}
}

func (r *RunConnector) adoptSeat(record dispatch.Record, payload runseat.Seat, floor signalFloor, now time.Time) bool {
	key := runSeatKey(payload.RunID, payload.SeatID)
	r.mu.Lock()
	defer r.mu.Unlock()
	seat := r.seats[key]
	switch {
	case seat != nil && (seat.workloadKey != "" || seat.attemptID != record.Spec.AttemptID):

		return false
	case seat == nil:
		if stored := r.store.pending[key]; stored != nil && stored.attemptID == record.Spec.AttemptID {
			seat = stored
		} else {
			seat = &runSeat{runID: payload.RunID, seatID: payload.SeatID, attemptID: payload.AttemptID, invocations: map[string]string{}}
		}
	}
	if stored := r.store.pending[key]; stored != nil && stored.attemptID == record.Spec.AttemptID {
		delete(r.store.pending, key)
	}
	r.fillSeatLocked(seat, record, payload, floor, now)
	r.seats[key] = seat
	r.store.replay = append(r.store.replay, record.WorkloadKey)
	r.changed()
	return true
}

func (r *RunConnector) fillSeatLocked(seat *runSeat, record dispatch.Record, payload runseat.Seat, floor signalFloor, now time.Time) {
	spec := record.Spec
	seat.workerID, seat.nodeID, seat.workloadKey, seat.executionID = record.WorkerID, spec.Identity.NodeID, record.WorkloadKey, spec.WorkloadID
	seat.role = cmp.Or(seat.role, payload.Role)
	seat.lifetime = cmp.Or(seat.lifetime, payload.Lifetime)
	seat.trustLevel = cmp.Or(seat.trustLevel, payload.TrustLevel)
	seat.start = adoptedStart(payload, r.keyID)
	if seat.runtime == "" && len(payload.Slots) > 0 {
		seat.runtime = payload.Slots[0].Sandbox.Runtime
	}
	if seat.resources == (runcontrol.ResourceRequest{}) {
		seat.resources = runcontrol.ResourceRequest{CPUMillis: spec.Resources.CPUMillis, MemoryBytes: spec.Resources.MemoryBytes,
			ScratchBytes: spec.Resources.ScratchBytes, SHMBytes: payload.SHMBytes}
	}
	if serve := payload.Serve; serve != nil && seat.serve == nil {
		seat.serve = &runcontrol.SeatOfferServe{Protocol: runcontrol.ServeSessionsProtocol, Slot: serve.Slot, Model: serve.Model,
			Options: serve.Options, PredictSHA256: serve.PredictSHA256}
		ticket := serve.Ticket
		seat.ticket, seat.shard, seat.head = &ticket, serve.Shard, serve.Head
	}
	if payload.Streams != nil && seat.offerStreams == nil {
		streams := payload.Streams.SeatOfferStreams
		seat.offerStreams = &streams
	}
	if seat.groupID == "" {

		for _, session := range r.sessions {
			for _, listed := range session.offer.Details.Seats {
				if session.offer.Details.RunID == seat.runID && listed.SeatID == seat.seatID && listed.AttemptID == seat.attemptID {
					seat.groupID, seat.rank = listed.GroupID, listed.Rank
				}
			}
		}
	}
	seat.status = "starting"
	if progress := record.Progress; progress != nil {
		seat.status = cmp.Or(progress.Outputs[runseat.ProgressStatus], seat.status)
		if seat.lifetime == "task" {
			seat.running = progress.Outputs[runseat.ProgressRunning]
		}
		seat.signals = max(seat.signals, inboxCount(progress.Outputs))
	}
	if seat.stopReason != "" {
		seat.status = "draining"
	}
	seat.signals = max(seat.signals, floor.sequence)
	seat.acked = max(seat.acked, floor.ackThrough)
	seat.handled = max(seat.handled, seat.acked)
	seat.persistedHandled = seat.handled
	if seat.invocations == nil {
		seat.invocations = map[string]string{}
	}
	for invocationID, messageID := range floor.invocations {
		seat.invocations[invocationID] = messageID
	}
	if seat.leaseExpiresAt.IsZero() {
		seat.leaseExpiresAt = now.Add(runcontrol.LeaseSeconds * time.Second)
	}
	seat.lastEntryAt, seat.adoptBy = now, now.Add(runAdoptGrace)
}

func adoptedStart(payload runseat.Seat, keyID string) *runcontrol.SeatStart {
	start := &runcontrol.SeatStart{HostHeader: runcontrol.HostHeader{Type: "seat_start", SchemaVersion: runcontrol.MemberHostSchemaVersion,
		RunID: payload.RunID}, SeatID: payload.SeatID, Role: payload.Role, Lifetime: payload.Lifetime, Backend: "external-workers",
		Holder:   runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: payload.Hotkey, AttemptID: payload.AttemptID},
		PlanHash: payload.PlanHash, Epoch: payload.Epoch, KeyID: keyID, Permissions: payload.Permissions, Session: payload.Session,
		Install: payload.Install}
	for _, slot := range payload.Slots {
		start.Slots = append(start.Slots, runcontrol.SeatSlot{Slot: slot.Slot, Package: slot.Package, Version: slot.Version,
			ArtifactSHA256: slot.ArtifactSHA256, Consumes: slot.Consumes, Produces: slot.Produces, Config: slot.Config})
	}
	return start
}

func (r *RunConnector) adoptServeLinks(records []dispatch.Record, now time.Time) int {
	backs := map[string]dispatch.Record{}
	for _, record := range records {
		if record.Source != dispatch.SourceRun || record.Spec.Kind != domain.KindRunServeBack || recordEnded(record) {
			continue
		}
		var back runseat.ServeBack
		if json.Unmarshal(record.Spec.Payload, &back) != nil {
			continue
		}
		if known, ok := backs[back.RelayID]; !ok || record.CreatedAt.After(known.CreatedAt) {
			backs[back.RelayID] = record
		}
	}
	pairs := map[string][]*serveLink{}
	for _, record := range records {
		_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
		if record.Source != dispatch.SourceRun || record.Spec.Kind != domain.KindRunRelay || recordEnded(record) || !strings.HasPrefix(relayID, "rlsv_") {
			continue
		}
		backRecord, ok := backs[relayID]
		var back runseat.ServeBack
		if !ok || json.Unmarshal(backRecord.Spec.Payload, &back) != nil {
			continue
		}
		link := &serveLink{homeID: backRecord.WorkerID, relayWorker: record.WorkerID, relayID: relayID, token: back.Token,
			relayKey: record.WorkloadKey, backKey: backRecord.WorkloadKey, expires: back.ExpiresAt, waiting: now, backTried: now,
			runtime: &runcontrol.SeatEndpoint{Protocol: runcontrol.RunRelaysProtocol, BaseURL: back.BaseURL, TLSCertificateSHA256: back.CertSHA}}
		if progress := backRecord.Progress; progress != nil {
			link.up = progress.Outputs[runseat.ServeBackProgressUp] == "true"
		}
		pairs[link.homeID] = append(pairs[link.homeID], link)
	}
	adopted := 0
	r.mu.Lock()
	defer r.mu.Unlock()
	for homeID, links := range pairs {
		if r.serveLinks[homeID] != nil {
			continue
		}

		slices.SortFunc(links, func(a, b *serveLink) int { return b.expires.Compare(a.expires) })
		current := links[0]
		if len(links) > 1 {
			current.previous = links[1]
		}
		r.serveLinks[homeID] = current
		adopted++
	}
	return adopted
}

func (r *RunConnector) replayResults(ctx context.Context) {
	if r.store == nil {
		return
	}
	for _, record := range r.tasks.Records() {
		if record.Source != dispatch.SourceRun || record.Result == nil || record.UpstreamDelivered {
			continue
		}
		result := *record.Result
		r.goSafe("replay_result", func() {
			if err := r.tasks.HandleResult(ctx, result); err != nil {
				log.Printf("deliver run plane result %s/%s again: %v", result.WorkloadID, result.AttemptID, err)
			}
		})
	}
}
