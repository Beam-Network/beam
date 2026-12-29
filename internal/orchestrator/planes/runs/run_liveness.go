package runs

import (
	"context"
	"log"
	"strconv"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (r *RunConnector) workerLive(workerID string, now time.Time) (bool, time.Time) {
	observation, ok := r.registry.Observation(workerID)
	if !ok || observation.ObservedAt.IsZero() || now.Sub(observation.ObservedAt) > actionWorkerMaxAge {
		return false, time.Time{}
	}
	return true, observation.ObservedAt
}

func (r *RunConnector) runHeartbeat(ctx context.Context) {
	ticker := time.NewTicker(actionHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		r.heartbeatTick(ctx)
	}
}

func (r *RunConnector) heartbeatTick(ctx context.Context) {
	defer r.contain("heartbeat")
	r.sendHeartbeat(ctx)
	r.housekeeping(ctx)
	r.capacityTick(ctx)
}

func (r *RunConnector) sendHeartbeat(ctx context.Context) {
	if r.NeedsRebuild() && !r.life.scheduled.Load() {

		log.Printf("run plane: no seat lease renewed while the plane waits for a rebuild")
		return
	}
	now := time.Now()
	seats := []runcontrol.HeartbeatSeat{}
	r.mu.Lock()
	for _, seat := range r.seats {
		if live, _ := r.workerLive(seat.workerID, now); !live {
			continue
		}
		status := seat.status
		if seat.start == nil || status == "" {
			status = "starting"
		}

		entry := runcontrol.HeartbeatSeat{RunID: seat.runID, SeatID: seat.seatID, Status: status,
			Relocate: r.relocating(runSeatKey(seat.runID, seat.seatID))}
		if seat.running != "" && seat.lifetime == "task" {
			running := seat.running
			entry.Running = &running
		}
		seats = append(seats, entry)
	}
	r.mu.Unlock()
	for len(seats) > 0 {
		batch := seats[:min(len(seats), runcontrol.MaxHeartbeatSeats)]
		seats = seats[len(batch):]
		value, err := r.request(ctx, "seat_heartbeat", runcontrol.SeatHeartbeat{Type: "seat_heartbeat",
			SchemaVersion: runcontrol.MemberHostSchemaVersion, MessageID: newMessageID(), SentAt: timestamp(now), Seats: batch})
		if err != nil {
			log.Printf("send seat heartbeat: %v", err)
			return
		}
		ack := value.(*runcontrol.SeatHeartbeatAck)
		if !ack.Accepted {
			log.Printf("seat heartbeat refused: %s", ack.Error.Code)
			continue
		}
		for _, lease := range ack.Leases {
			if lease.Renewed {
				if expires, err := time.Parse(time.RFC3339Nano, lease.LeaseExpiresAt); err == nil {
					r.mu.Lock()
					if seat, ok := r.seats[runSeatKey(lease.RunID, lease.SeatID)]; ok {
						seat.leaseExpiresAt = expires
					}
					r.mu.Unlock()
				}
				continue
			}
			log.Printf("stop seat %s/%s: lease not renewed (%s)", lease.RunID, lease.SeatID, lease.Reason)
			r.stopSeat(ctx, lease.RunID, lease.SeatID, "lease "+lease.Reason)
		}
	}
}

func (r *RunConnector) housekeeping(ctx context.Context) {
	now := time.Now()
	var stop, acks, silent []*runSeat
	r.mu.Lock()
	for _, seat := range r.seats {
		switch {
		case seat.start == nil && now.After(seat.offerExpiresAt.Add(runcontrol.LeaseSeconds*time.Second)) && now.After(seat.leaseExpiresAt):

			delete(r.seats, runSeatKey(seat.runID, seat.seatID))
			r.changed()
		case seat.stopReason != "" && now.After(seat.stopAt):
			stop = append(stop, seat)
		case seat.stopReason == "" && !seat.adoptBy.IsZero() && now.After(seat.adoptBy):

			seat.stopReason, seat.stopAt = "its Worker no longer reports it", now
			stop = append(stop, seat)
		case seat.start != nil && now.After(seat.leaseExpiresAt.Add(actionHeartbeatInterval)):

			seat.stopReason, seat.stopAt = "lost", now
			stop = append(stop, seat)
		case seat.start != nil && seat.handled > seat.acked:
			acks = append(acks, seat)
		}
		if seat.start != nil && seat.stopReason == "" && (seat.status == "ready" || seat.status == "idle" || seat.status == "busy") &&
			now.Sub(seat.lastEntryAt) > runcontrol.LogHeartbeatSeconds*time.Second {
			silent = append(silent, seat)
		}
	}
	r.mu.Unlock()
	for _, seat := range stop {
		r.stopSeat(ctx, seat.runID, seat.seatID, "seat stopped: "+seat.stopReason)
	}
	r.expireSessions(ctx, now)
	r.expireWorkspaces(ctx, now)
	for _, seat := range acks {
		r.acknowledge(ctx, seat.runID, seat.seatID, true)
	}
	for _, seat := range silent {
		r.mu.Lock()
		snapshot := *seat
		r.mu.Unlock()
		r.appendEntry(snapshot, runcontrol.EntryMemberHeartbeat, "hb"+strconv.FormatInt(now.Unix()/runcontrol.LogHeartbeatSeconds, 10),
			runcontrol.MemberHeartbeat{SeatID: snapshot.seatID, Status: snapshot.status})
	}
}

func (r *RunConnector) stopSeat(ctx context.Context, runID, seatID, reason string) {
	r.mu.Lock()
	seat, ok := r.seats[runSeatKey(runID, seatID)]
	if !ok {
		r.mu.Unlock()
		return
	}
	if seat.stopReason == "" {
		seat.stopReason = "stopped"
	}
	workloadKey := seat.workloadKey
	if seat.start == nil {
		delete(r.seats, runSeatKey(runID, seatID))
		r.changed()
	}
	r.mu.Unlock()
	if workloadKey == "" {
		return
	}
	if record, found := r.tasks.Record(workloadKey); found {
		r.stopRecord(ctx, record, reason)
	}
}

func recordEnded(record dispatch.Record) bool {
	switch record.State {
	case dispatch.StateCompleted, dispatch.StateFailed, dispatch.StateCancelled, dispatch.StateRejected:
		return true
	}
	return false
}

func (r *RunConnector) stopRecord(ctx context.Context, record dispatch.Record, reason string) {
	if recordEnded(record) {
		return
	}
	if live, _ := r.workerLive(record.WorkerID, time.Now()); live {
		if err := r.tasks.Cancel(ctx, record.WorkloadKey, reason); err == nil {
			return
		} else {
			log.Printf("cancel run seat %s: %v", record.Spec.AttemptID, err)
		}
	}
	result := domain.Result{WorkloadID: record.Spec.WorkloadID, AttemptID: record.Spec.AttemptID, State: domain.StateCancelled,
		ErrorCode: "cancelled", ErrorMessage: "stopped without its Worker: " + reason, CompletedAt: time.Now()}
	r.goSafe("close_seat", func() {
		if err := r.tasks.HandleResult(ctx, result); err != nil {
			log.Printf("close run seat %s: %v", record.Spec.AttemptID, err)
		}
	})
}

func (r *RunConnector) closeOrphans(ctx context.Context) {
	r.adoptRecords()
	r.adoptEffects(ctx)
	r.stopOrphanServeRelays(ctx)
	r.adoptRelays()
	known := map[string]bool{}
	r.mu.Lock()
	for _, seat := range r.seats {
		known[seat.workloadKey] = true
	}
	r.mu.Unlock()
	for _, record := range r.tasks.Records() {
		if record.Source == dispatch.SourceRun && record.Spec.Kind == domain.KindRunSeat && !known[record.WorkloadKey] {
			r.stopRecord(ctx, record, "the orchestrator no longer holds this seat")
		}
	}
	r.replayResults(ctx)
}
