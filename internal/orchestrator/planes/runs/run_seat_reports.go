package runs

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (r *RunConnector) DeliverProgress(ctx context.Context, record dispatch.Record, progress domain.Progress) (err error) {
	defer r.containErr("deliver_progress", &err)
	r.deliverProgress(ctx, record, progress, true)
	return nil
}

func (r *RunConnector) deliverProgress(ctx context.Context, record dispatch.Record, progress domain.Progress, reported bool) {
	if record.Spec.Kind == domain.KindRunWorkspace {
		r.deliverWorkspaceProgress(ctx, record, progress)
		return
	}
	if record.Spec.Kind == domain.KindRunServeBack {
		r.deliverServeBackProgress(ctx, record, progress)
		return
	}
	if record.Spec.Kind == domain.KindRunRelay {
		if !r.deliverServeRelayProgress(ctx, record, progress) {
			r.deliverRelayProgress(record, progress)
		}
		return
	}
	if record.Spec.Kind != domain.KindRunSeat {
		return
	}
	runID, seatID, ok := strings.Cut(record.Spec.Source.Reference, "/")
	if !ok {
		return
	}
	r.mu.Lock()
	if seat, found := r.seats[runSeatKey(runID, seatID)]; found && seat.attemptID == record.Spec.AttemptID {
		if status := progress.Outputs[runseat.ProgressStatus]; status != "" && seat.stopReason == "" {
			seat.status = status
		}
		if reported {

			seat.adoptBy = time.Time{}
		}
	}
	r.mu.Unlock()
	if calls := progress.Outputs[runseat.ProgressCalls]; calls != "" {

		r.noteCalls(runID, seatID, calls)
	}
	if reported {
		r.relayProgress(runID, seatID, record.Spec.AttemptID, progress.Outputs)
	}
	r.takeEvents(ctx, runID, seatID, record.Spec.AttemptID, progress.Outputs[runseat.ProgressEvents])
}

const progressRelayInterval = runcontrol.ProgressMinIntervalSeconds*time.Second + 250*time.Millisecond

func (r *RunConnector) relayProgress(runID, seatID, attemptID string, outputs map[string]string) {
	encoded := outputs[runseat.ProgressLive]
	if encoded == "" {
		return
	}
	var live runseat.LiveProgress
	if json.Unmarshal([]byte(encoded), &live) != nil || live.InvocationID == "" || live.InvocationID != outputs[runseat.ProgressRunning] {
		return
	}
	now := time.Now()
	r.mu.Lock()
	seat, found := r.seats[runSeatKey(runID, seatID)]
	if !found || seat.attemptID != attemptID || seat.stopReason != "" ||
		(seat.progressInvocation == live.InvocationID && live.Seq <= seat.progressSeq) || now.Sub(seat.progressSentAt) < progressRelayInterval {
		r.mu.Unlock()
		return
	}
	seat.progressInvocation, seat.progressSeq, seat.progressSentAt = live.InvocationID, live.Seq, now
	r.mu.Unlock()
	message := runcontrol.SeatProgress{Type: "seat_progress", SchemaVersion: runcontrol.MemberHostSchemaVersion, MessageID: newMessageID(),
		RunID: runID, SeatID: seatID, SentAt: now.UTC().Format(time.RFC3339Nano), InvocationID: live.InvocationID,
		Phase: "compute", Transfers: []runcontrol.ProgressTransfer{}}
	if runcontrol.ValidProgressCount(live.Steps) {
		message.Steps = live.Steps
	}
	if runcontrol.ValidProgressCount(live.Epochs) {
		message.Epochs = live.Epochs
	}
	if runcontrol.ValidProgressMetrics(live.Metrics) {
		message.Metrics = live.Metrics
	}
	if runcontrol.ValidProgressSample(live.Sample) {
		message.Sample = live.Sample
	}
	r.publish("seat_progress", message)
}

func (r *RunConnector) DeliverResult(ctx context.Context, record dispatch.Record, result domain.Result) (err error) {
	defer r.containErr("deliver_result", &err)
	if record.Spec.Kind == domain.KindRunWorkspace {
		r.deliverWorkspaceResult(ctx, record, result)
		return nil
	}
	if r.deliverServeRelayResult(ctx, record) {
		return nil
	}
	if record.Spec.Kind == domain.KindRunRelay {
		r.deliverRelayResult(record, result)
		return nil
	}
	runID, seatID, ok := strings.Cut(record.Spec.Source.Reference, "/")
	if !ok {
		return nil
	}
	if record.Spec.Kind == domain.KindRunSignal {
		var signal runseat.Signal
		if result.State == domain.StateCompleted || json.Unmarshal(record.Spec.Payload, &signal) != nil || signal.Message == nil {
			return nil
		}
		r.mu.Lock()
		seat, live := r.liveSeat(runID, seatID)
		var target runSeat
		if live {
			target = *seat
		}
		r.mu.Unlock()
		try, _ := strconv.Atoi(record.Spec.AttemptID[strings.LastIndex(record.Spec.AttemptID, "-")+1:])
		if live && target.attemptID == signal.AttemptID {
			r.goSafe("signal", func() {
				r.signalFailed(ctx, target, signal, try, errors.New(fallback(result.ErrorMessage, "the signal failed on the Worker")))
			})
		}
		return nil
	}
	if record.Spec.Kind != domain.KindRunSeat {
		return nil
	}
	r.takeEvents(ctx, runID, seatID, record.Spec.AttemptID, result.Outputs[runseat.ResultEvents])
	r.mu.Lock()
	seat, found := r.seats[runSeatKey(runID, seatID)]
	if !found || seat.attemptID != record.Spec.AttemptID {
		r.mu.Unlock()
		return nil
	}
	ended := *seat
	delete(r.seats, runSeatKey(runID, seatID))
	delete(r.produced, runSeatKey(runID, seatID))
	delete(r.deliveries, runSeatKey(runID, seatID))
	r.forgetRunLocked(runID)
	r.mu.Unlock()

	r.changed()
	switch {
	case ended.left:
	case ended.stopReason == "drained":
		r.appendEntry(ended, runcontrol.EntryMemberLeft, "left", runcontrol.MemberLeft{SeatID: seatID, Reason: "drained"})
	case ended.stopReason == reclaimStopReason:

		r.appendEntry(ended, runcontrol.EntryMemberLeft, "left", runcontrol.MemberLeft{SeatID: seatID, Reason: r.reclaimedReason()})
	case ended.stopReason == "":

		detail := clip(fallback(result.ErrorMessage, "the seat host ended"), 512)
		r.appendEntry(ended, runcontrol.EntryMemberLeft, "left", runcontrol.MemberLeft{SeatID: seatID, Reason: "failed",
			Failure: &runcontrol.Failure{Code: "sandbox_failed", Detail: &detail}})
		r.noteSeatFailure(runSeatKey(runID, seatID), ended.workerID, ended.executionID, ended.attemptID)
	}

	r.persist()
	if err := r.updateExchange(ctx, runID); err != nil {
		log.Printf("exchange circuit of run %s: %v", runID, err)
	}
	return nil
}

func (r *RunConnector) takeEvents(ctx context.Context, runID, seatID, attemptID, encoded string) {
	if encoded == "" {
		return
	}
	var events []runseat.Event
	if err := json.Unmarshal([]byte(encoded), &events); err != nil {
		log.Printf("seat %s reported unreadable events: %v", attemptID, err)
		return
	}
	slices.SortFunc(events, func(a, b runseat.Event) int { return int(a.Seq - b.Seq) })
	for _, event := range events {
		r.mu.Lock()
		seat, ok := r.seats[runSeatKey(runID, seatID)]
		fresh := ok && seat.attemptID == attemptID && event.Seq == seat.handled+1
		if fresh {
			seat.handled, seat.handling = event.Seq, event.Seq
		}
		r.mu.Unlock()
		if fresh {
			r.handleEvent(runID, seatID, event)

			r.noteProduced(ctx, runID, seatID, producedOf(event))
			r.mu.Lock()
			if seat.handling == event.Seq {
				seat.handling = 0
			}
			r.mu.Unlock()
		}
	}
	r.acknowledge(ctx, runID, seatID, false)
}

func (r *RunConnector) acknowledge(ctx context.Context, runID, seatID string, force bool) {
	r.mu.Lock()
	seat, ok := r.liveSeat(runID, seatID)
	var through int64
	if ok {
		through = r.ackThroughLocked(seat)
	}
	if !ok || through <= seat.acked || (!force && time.Since(seat.ackedAt) < runAckInterval) {
		r.mu.Unlock()
		return
	}
	seat.acked, seat.ackedAt = through, time.Now()
	target := *seat
	r.mu.Unlock()
	r.goSafe("signal", func() {
		r.sendSignal(ctx, target, runseat.Signal{RunID: runID, SeatID: seatID, AttemptID: target.attemptID, AckThrough: target.acked}, 1)
	})
}

func (r *RunConnector) ackThroughLocked(seat *runSeat) int64 {
	if r.writesAhead() {
		return min(seat.handled, seat.persistedHandled)
	}
	return seat.handled
}
