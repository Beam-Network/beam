package runs

import (
	"context"
	"encoding/json"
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

func (r *RunConnector) handleSeatStart(ctx context.Context, start *runcontrol.SeatStart) runcontrol.SeatAck {
	messageID, runID, seatID := start.MessageID, start.RunID, start.SeatID
	refuse := func(code, detail string) runcontrol.SeatAck {
		log.Printf("refuse seat_start %s/%s: %s: %s", runID, seatID, code, detail)
		return r.seatAck(&messageID, &runID, &seatID, code, detail)
	}
	r.mu.Lock()
	seat, ok := r.seats[runSeatKey(start.RunID, start.SeatID)]
	var snapshot runSeat
	if ok {
		snapshot = *seat
	}
	r.mu.Unlock()
	switch {
	case !ok || start.Holder.Kind != "orchestrator" || start.Holder.AttemptID != snapshot.attemptID || !r.ownHotkey(start.Holder.Hotkey):
		return refuse("seat_unknown", "this seat was not provisioned here for this attempt")
	case start.Backend != "external-workers":
		return refuse("invalid_payload", "only external-workers seats run on an orchestrator")
	case start.Lifetime != snapshot.lifetime:
		return refuse("lifetime_unsupported", "the lifetime differs from the offer's")
	case !slices.Contains(r.policy.TrustLevels, snapshot.trustLevel):
		return refuse("trust_level_refused", "trust level "+snapshot.trustLevel+" is not accepted here")
	case start.KeyID != r.keyID:
		return refuse("invalid_payload", "the seat's key "+start.KeyID+" is not this orchestrator's run-log key")
	}
	if lease, err := time.Parse(time.RFC3339Nano, start.LeaseExpiresAt); err != nil || !time.Now().Before(lease) {
		return refuse("lease_expired", "the seat's lease has expired")
	}
	if snapshot.start != nil {

		if record, found := r.tasks.Record(snapshot.workloadKey); found && !recordEnded(record) {
			return r.seatAck(&messageID, &runID, &seatID, "", "")
		}
		return refuse("resources_unavailable", "the seat's Worker no longer runs it")
	}
	payload, code, detail := r.seatPayload(start, snapshot)
	if code != "" {
		return refuse(code, detail)
	}
	if lanesStart(start) {

		if payload.Streams, code, detail = r.seatStreams(start, snapshot); code != "" {
			return refuse(code, detail)
		}
	}
	now := time.Now()
	encoded, err := json.Marshal(payload)
	if err != nil {
		return refuse("invalid_payload", err.Error())
	}
	required := []string{runseat.Capability}
	if snapshot.serve != nil {
		required = append(required, runseat.ServeCapability)
	}
	if snapshot.head {
		required = append(required, runseat.ServeHeadCapability)
	}
	if grantServe(snapshot.serve) {
		required = append(required, runseat.ServeGrantCapability)
	}
	if startReadsWithRunGrant(start) {
		required = append(required, runseat.ModelsGrantCapability)
	}

	spec := domain.Spec{
		WorkloadID: snapshot.executionID, AttemptID: snapshot.attemptID, Kind: domain.KindRunSeat, Class: domain.ClassService,
		Source:               domain.Source{System: runseat.SourceSystem, Reference: runseat.SeatReference(start.RunID, start.SeatID)},
		RequiredCapabilities: required,
		Resources:            seatResources(snapshot.resources),
		Lease:                domain.Lease{OfferExpiresAt: now.Add(30 * time.Second), AssignmentExpiresAt: now.Add(runSeatAssignment)},
		Security:             domain.SecurityPolicy{TrustProfile: "run-engine-" + snapshot.trustLevel},
		Payload:              encoded,
	}
	record, err := r.tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: snapshot.attemptID,
		Spec: spec, WorkerID: snapshot.workerID, NodeID: snapshot.nodeID})
	if err != nil && record.State == dispatch.StateRejected && strings.Contains(err.Error(), runseat.PolicyRefused) {

		return refuse("policy_refused", err.Error())
	}
	if err != nil {
		return refuse("resources_unavailable", err.Error())
	}
	r.mu.Lock()
	if seat := r.seats[runSeatKey(start.RunID, start.SeatID)]; seat != nil {
		seat.start, seat.startMessageID, seat.workloadKey, seat.status = start, start.MessageID, record.WorkloadKey, "starting"
		if lease, err := time.Parse(time.RFC3339Nano, start.LeaseExpiresAt); err == nil {
			seat.leaseExpiresAt = lease
		}
	}
	r.mu.Unlock()

	r.persist()

	if err := r.updateExchange(ctx, start.RunID); err != nil {
		log.Printf("exchange circuit of run %s: %v", start.RunID, err)
	}
	return r.seatAck(&messageID, &runID, &seatID, "", "")
}

func (r *RunConnector) seatPayload(start *runcontrol.SeatStart, seat runSeat) (runseat.Seat, string, string) {
	payload := runseat.Seat{RunID: start.RunID, SeatID: start.SeatID, AttemptID: seat.attemptID, Role: start.Role,
		Lifetime: start.Lifetime, Hotkey: start.Holder.Hotkey, TrustLevel: seat.trustLevel, PlanHash: start.PlanHash,
		Epoch: start.Epoch, Permissions: start.Permissions, Session: start.Session, Install: start.Install,
		MemoryBytes: seat.resources.MemoryBytes, SHMBytes: seat.resources.SHMBytes,
		ExchangeCircuitID: runExchangeCircuitID(start.RunID), Peers: []runseat.Peer{}}
	if payload.Permissions == nil {
		payload.Permissions = []string{}
	}
	if payload.Install == nil {
		payload.Install = []runcontrol.Install{}
	}
	for _, slot := range start.Slots {
		if !slices.ContainsFunc(seat.slots, func(offered runcontrol.OfferSlot) bool {
			return offered.Slot == slot.Slot && offered.Package == slot.Package && offered.Version == slot.Version &&
				offered.ArtifactSHA256 == slot.ArtifactSHA256
		}) {
			return runseat.Seat{}, "invalid_payload", "action " + slot.Package + "@" + slot.Version + " of slot " + slot.Slot + " is not the offer's"
		}

		if runtime := slot.Descriptor.Sandbox.Runtime; runtime != seat.runtime {
			return runseat.Seat{}, "invalid_payload", "action " + slot.Package + "@" + slot.Version + " runs on " + runtime + ", not the offer's " + seat.runtime
		}
		action := runseat.NewSlotAction(slot)
		action.ImagePull = r.policy.imagePull(action.Sandbox)
		payload.Slots = append(payload.Slots, action)
		if len(action.Models) > 0 {

			payload.ModelHubOrigins = r.policy.ServeHubOrigins
		}
	}
	var refs []runcontrol.ArtifactRef
	for _, install := range start.Install {
		refs = append(refs, install.Artifact)
	}
	payload.Peers = r.peersFor(start.RunID, refs, nil)
	if seat.serve != nil {

		if seat.ticket == nil || start.Lifetime != "session" || len(payload.Slots) != 1 || payload.Slots[0].Slot != seat.serve.Slot {
			return runseat.Seat{}, "invalid_payload", "a serve seat runs its offer's serve slot, as a session, with its ticket"
		}
		payload.Serve = &runseat.Serve{Slot: seat.serve.Slot, Model: seat.serve.Model, Options: seat.serve.Options,
			PredictSHA256: seat.serve.PredictSHA256, Ticket: *seat.ticket, Shard: seat.shard, Head: seat.head,
			HubAccess: seat.serve.HubAccess, ImagePullRegistries: r.policy.ImagePullRegistries, HubOrigins: r.policy.ServeHubOrigins}
	}
	return payload, "", ""
}

func (r *RunConnector) peersFor(runID string, refs []runcontrol.ArtifactRef, recipients []runcontrol.Endpoint) []runseat.Peer {
	r.mu.Lock()
	defer r.mu.Unlock()
	peers := []runseat.Peer{}
	add := func(seat *runSeat) {
		if seat == nil || seat.start == nil || slices.ContainsFunc(peers, func(peer runseat.Peer) bool { return peer.AttemptID == seat.attemptID }) {
			return
		}
		peers = append(peers, runseat.Peer{SeatID: seat.seatID, AttemptID: seat.attemptID, WorkerID: seat.workerID, NodeID: seat.nodeID})
	}
	for _, ref := range refs {
		if ref.Location.Kind != "seat-workspace" || !r.ownHotkey(ref.Location.Hotkey) {
			continue
		}
		for _, seat := range r.seats {
			if seat.attemptID == ref.Location.AttemptID {
				add(seat)
			}
		}
	}
	for _, end := range recipients {
		if end.Kind == "seat" && end.Backend == "external-workers" && r.ownHotkey(end.Hotkey) {
			add(r.seats[runSeatKey(runID, end.SeatID)])
		}
	}
	return peers
}

func (r *RunConnector) liveSeat(runID, seatID string) (*runSeat, bool) {
	seat, ok := r.seats[runSeatKey(runID, seatID)]
	return seat, ok && seat.start != nil && seat.stopReason == ""
}

func (r *RunConnector) handleTaskInvoke(ctx context.Context, invoke *runcontrol.TaskInvoke) runcontrol.TaskAck {
	messageID, runID, seatID, invocationID := invoke.MessageID, invoke.RunID, invoke.SeatID, invoke.InvocationID
	refuse := func(code, detail string) runcontrol.TaskAck {
		log.Printf("refuse task_invoke %s on %s/%s: %s: %s", invocationID, runID, seatID, code, detail)
		return r.taskAck(&messageID, &runID, &seatID, &invocationID, code, detail)
	}
	now := time.Now()
	r.mu.Lock()
	seat, ok := r.liveSeat(invoke.RunID, invoke.SeatID)
	if !ok || !r.ownHotkey(invoke.Self.Hotkey) {
		r.mu.Unlock()
		return refuse("seat_unknown", "no started seat here")
	}
	if previous, seen := seat.invocations[invoke.InvocationID]; seen {
		r.mu.Unlock()
		if previous == invoke.MessageID {

			return r.taskAck(&messageID, &runID, &seatID, &invocationID, "", "")
		}
		return refuse("invocation_duplicate", "this invocation was already invoked")
	}
	var code, detail string
	switch {
	case seat.lifetime != "task":
		code, detail = "invalid_payload", "a session seat takes no task invocation"
	case !slices.ContainsFunc(seat.start.Slots, func(slot runcontrol.SeatSlot) bool { return slot.Slot == invoke.Slot }):
		code, detail = "slot_unknown", "the seat does not run slot "+invoke.Slot
	case seat.running != "":
		code, detail = "seat_busy", "the seat runs invocation "+seat.running
	}
	if code == "" {
		if lease, err := time.Parse(time.RFC3339Nano, invoke.LeaseExpiresAt); err != nil || !now.Before(lease) {
			code, detail = "lease_expired", "the invocation's lease has expired"
		} else if invoke.DeadlineAt != nil {
			if deadline, err := time.Parse(time.RFC3339Nano, *invoke.DeadlineAt); err != nil || !now.Before(deadline) {
				code, detail = "deadline_passed", "the invocation's deadline has passed"
			}
		}
	}
	if code != "" {
		r.mu.Unlock()
		return refuse(code, detail)
	}
	seat.invocations[invoke.InvocationID] = invoke.MessageID
	seat.running = invoke.InvocationID
	seat.signals++
	signal := runseat.Signal{RunID: seat.runID, SeatID: seat.seatID, AttemptID: seat.attemptID, Sequence: seat.signals,
		AckThrough: r.ackThroughLocked(seat), Message: &runseat.Message{Type: runseat.MessageTaskInvoke, TaskInvoke: invoke}}
	target := *seat
	r.mu.Unlock()
	var refs []runcontrol.ArtifactRef
	for _, input := range invoke.Inputs {
		refs = append(refs, input.Artifacts...)
	}
	signal.Message.Peers = r.peersFor(invoke.RunID, refs, exchangeRecipients(invoke.Outputs))
	r.noteDeliveries(ctx, runID, seatID, deliveriesOf(invoke.Outputs, outputResult{invocationID: invocationID}))

	r.goSafe("signal", func() { r.sendSignal(ctx, target, signal, 1) })
	return r.taskAck(&messageID, &runID, &seatID, &invocationID, "", "")
}

func (r *RunConnector) handleTaskCancel(ctx context.Context, cancel *runcontrol.TaskCancel) {
	r.forward(ctx, cancel.RunID, cancel.SeatID, runseat.Message{Type: runseat.MessageTaskCancel, TaskCancel: cancel})
}

func (r *RunConnector) handleTaskStop(ctx context.Context, stop *runcontrol.TaskStop) {
	r.forward(ctx, stop.RunID, stop.SeatID, runseat.Message{Type: runseat.MessageTaskStop, TaskStop: stop})
}

func exchangeRecipients(outputs []runcontrol.OutputDeliveries) []runcontrol.Endpoint {
	var recipients []runcontrol.Endpoint
	for _, output := range outputs {
		for _, delivery := range output.Deliveries {
			if delivery.Transport == runcontrol.TransportExchange {
				recipients = append(recipients, delivery.To...)
			}
		}
	}
	return recipients
}

func (r *RunConnector) handleSessionSignal(ctx context.Context, signal *runcontrol.SessionSignal) {
	refs := make([]runcontrol.ArtifactRef, 0, len(signal.Artifacts))
	for _, entry := range signal.Artifacts {
		refs = append(refs, entry.Artifact)
	}
	if result, asks := signalResult(signal.Frame); asks {
		r.noteDeliveries(ctx, signal.RunID, signal.SeatID, deliveriesOf(signal.Outputs, result))
	}
	r.forward(ctx, signal.RunID, signal.SeatID, runseat.Message{Type: runseat.MessageSessionSignal, SessionSignal: signal,
		Peers: r.peersFor(signal.RunID, refs, exchangeRecipients(signal.Outputs))})
}

func (r *RunConnector) handleSeatStop(ctx context.Context, stop *runcontrol.SeatStop) {
	r.mu.Lock()
	seat, ok := r.seats[runSeatKey(stop.RunID, stop.SeatID)]
	if ok && seat.start == nil {

		delete(r.seats, runSeatKey(stop.RunID, stop.SeatID))
		r.mu.Unlock()
		r.changed()
		return
	}
	if !ok || seat.stopReason != "" {
		r.mu.Unlock()
		return
	}
	seat.stopReason = stop.Reason
	seat.stopAt = time.Now().Add(time.Duration(stop.GraceSeconds)*time.Second + runStopMargin)
	seat.status = "draining"
	seat.signals++
	signal := runseat.Signal{RunID: seat.runID, SeatID: seat.seatID, AttemptID: seat.attemptID, Sequence: seat.signals,
		AckThrough: r.ackThroughLocked(seat), Message: &runseat.Message{Type: runseat.MessageSeatStop, SeatStop: stop}}
	target := *seat
	r.mu.Unlock()
	r.persist()
	r.goSafe("signal", func() { r.sendSignal(ctx, target, signal, 1) })
}

func (r *RunConnector) forward(ctx context.Context, runID, seatID string, message runseat.Message) {
	r.mu.Lock()
	seat, ok := r.liveSeat(runID, seatID)
	if !ok || (message.Type == runseat.MessageSessionSignal && seat.lifetime != "session") {
		r.mu.Unlock()
		log.Printf("drop run plane %s for %s/%s: no started seat for it here", message.Type, runID, seatID)
		return
	}
	seat.signals++
	signal := runseat.Signal{RunID: runID, SeatID: seatID, AttemptID: seat.attemptID, Sequence: seat.signals,
		AckThrough: r.ackThroughLocked(seat), Message: &message}
	target := *seat
	r.mu.Unlock()
	r.goSafe("signal", func() { r.sendSignal(ctx, target, signal, 1) })
}

func (r *RunConnector) sendSignal(ctx context.Context, seat runSeat, signal runseat.Signal, try int) {
	payload, err := json.Marshal(signal)
	if err != nil {
		log.Printf("encode run signal for %s: %v", seat.attemptID, err)
		return
	}
	now := time.Now()
	attemptID := "s" + strconv.FormatInt(signal.Sequence, 10) + "-" + strconv.Itoa(try)
	if signal.Message == nil {
		attemptID = "a" + strconv.FormatInt(signal.AckThrough, 10) + "-" + strconv.FormatInt(now.UnixMilli(), 10)
	}
	spec := domain.Spec{
		WorkloadID: "sig_" + seat.attemptID, AttemptID: attemptID, Kind: domain.KindRunSignal, Class: domain.ClassJob,
		Source:               domain.Source{System: runseat.SourceSystem, Reference: runseat.SeatReference(seat.runID, seat.seatID)},
		RequiredCapabilities: []string{runseat.Capability},
		Lease:                domain.Lease{OfferExpiresAt: now.Add(30 * time.Second), AssignmentExpiresAt: now.Add(2 * time.Minute)},
		Security:             domain.SecurityPolicy{TrustProfile: "run-engine-signal"},
		Payload:              payload,
	}
	_, err = r.tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: spec.Key(), Spec: spec,
		WorkerID: seat.workerID, NodeID: seat.nodeID})
	if err == nil || signal.Message == nil {
		if err != nil {
			log.Printf("acknowledge events of seat %s: %v", seat.attemptID, err)
		}
		return
	}
	r.signalFailed(ctx, seat, signal, try, err)
}

func (r *RunConnector) signalFailed(ctx context.Context, seat runSeat, signal runseat.Signal, try int, cause error) {
	if try < 3 && ctx.Err() == nil {
		log.Printf("run signal %d for seat %s failed (try %d): %v", signal.Sequence, seat.attemptID, try, cause)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(try) * time.Second):
		}
		r.sendSignal(ctx, seat, signal, try+1)
		return
	}
	log.Printf("run signal %d for seat %s not delivered: %v", signal.Sequence, seat.attemptID, cause)
	if signal.Message.Type != runseat.MessageTaskInvoke {
		return
	}
	invoke := signal.Message.TaskInvoke
	detail := clip("the invocation did not reach the seat's Worker: "+cause.Error(), 256)
	r.handleEvent(seat.runID, seat.seatID, runseat.Event{Seq: 0, Kind: runseat.EventTaskResult, At: timestamp(time.Now()),
		TaskResult: &runseat.TaskResult{StepRef: invoke.StepRef, InvocationID: invoke.InvocationID,
			Outputs: []runcontrol.PortArtifact{}, Metrics: map[string]float64{},
			Failure: &runcontrol.TaskFailure{Code: "sandbox_failed", Detail: &detail, Retryable: true}}})
}
