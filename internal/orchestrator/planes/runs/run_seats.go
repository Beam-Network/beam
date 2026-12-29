package runs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type runSeat struct {
	runID, seatID, offerID, groupID     string
	role, lifetime, runtime, trustLevel string
	executionID, attemptID              string
	attempt, rank                       int64
	workerID, nodeID                    string
	resources                           runcontrol.ResourceRequest
	slots                               []runcontrol.OfferSlot
	offerExpiresAt, leaseExpiresAt      time.Time
	start                               *runcontrol.SeatStart
	startMessageID                      string
	workloadKey                         string
	status, running                     string
	signals                             int64
	invocations                         map[string]string
	handled, acked                      int64
	ackedAt, lastEntryAt                time.Time
	stopReason                          string
	stopAt                              time.Time
	left                                bool

	serve  *runcontrol.SeatOfferServe
	ticket *runcontrol.ServeTicket

	shard *runcontrol.OfferShard

	head bool

	endpoints    map[string]*runcontrol.SeatEndpoint
	runtimeAcked map[string]bool

	offerStreams *runcontrol.SeatOfferStreams

	streams *runcontrol.SeatStreams

	spreadKey string

	reportedClass string

	persistedHandled, handling, eventSeq int64
	eventAt                              string
	adoptBy                              time.Time

	signedPast map[string]int64

	progressInvocation string
	progressSeq        int64
	progressSentAt     time.Time
}

func runSeatKey(runID, seatID string) string { return runID + "/" + seatID }

func (r *RunConnector) handleSeatOffer(ctx context.Context, offer *runcontrol.SeatOffer) {
	reject := func(reason, detail string) {
		text := clip(detail, 256)
		r.logRejection(offer, reason, text, time.Now())
		value, err := r.request(ctx, "seat_offer_rejected", runcontrol.SeatOfferRejected{Header: runHeader("seat_offer_rejected"),
			RunID: offer.RunID, OfferID: offer.OfferID, Reason: reason, Detail: &text})
		if err != nil {
			log.Printf("reject seat offer %s: %v", offer.OfferID, err)
		} else if ack := value.(*runcontrol.SeatOfferRejectedAck); !ack.Accepted {
			log.Printf("seat offer %s rejection refused: %s", offer.OfferID, ack.Error.Code)
		}
	}
	expires, err := time.Parse(time.RFC3339Nano, offer.OfferExpiresAt)
	if err == nil && !time.Now().Before(expires) {
		log.Printf("ignore expired seat offer %s", offer.OfferID)
		return
	}
	switch {
	case !slices.Contains(r.policy.Runtimes, offer.Runtime) || (offer.Resources.GPU != nil && offer.Runtime != "oci"):
		reject("runtime_unsupported", "runtime "+offer.Runtime+" is not offered here")
		return
	case !slices.Contains(r.policy.TrustLevels, offer.TrustLevel):
		reject("policy_refused", "trust level "+offer.TrustLevel+" is not accepted here")
		return
	case offer.Lifetime != "task" && offer.Lifetime != "session":
		reject("lifetime_unsupported", "lifetime "+offer.Lifetime+" is not supported")
		return
	case offer.Serve != nil && !r.policy.Serve:
		reject("policy_refused", "this orchestrator hosts no serve seats (run.serve)")
		return
	case offer.Serve != nil && offer.Runtime != "oci":
		reject("runtime_unsupported", "a serve seat runs in a container (oci)")
		return
	case offer.Serve != nil && runseat.ForbiddenHubOrigin(r.policy.ServeHubOrigins, offer.Serve.Model) != "":

		reject("policy_refused", "the Beam Hub "+runseat.ForbiddenHubOrigin(r.policy.ServeHubOrigins, offer.Serve.Model)+" is not one this orchestrator allows (--serve-hub-origins)")
		return
	case r.policy.NoServeHeads && slices.ContainsFunc(offer.Seats, func(seat runcontrol.OfferSeat) bool { return seat.Head }):
		reject("policy_refused", "this orchestrator runs no split heads on its Workers (--serve-heads=false)")
		return
	case offer.Streams != nil && offer.Runtime != "oci":
		reject("runtime_unsupported", "a lane seat's seat socket needs a container (oci)")
		return
	}
	seats, err := r.provisionSeats(offer, expires)
	if err != nil {
		reject("no_capacity", err.Error())
		return
	}
	provisioned := r.seatProvisioned(offer, seats)

	r.persist()
	value, err := r.request(ctx, "seat_provisioned", provisioned)
	if err != nil {

		log.Printf("send seat_provisioned for offer %s: %v", offer.OfferID, err)
		return
	}
	if ack := value.(*runcontrol.SeatProvisionedAck); !ack.Accepted {
		log.Printf("seat offer %s provisioning refused: %s", offer.OfferID, ack.Error.Code)
		r.mu.Lock()
		for _, seat := range seats {
			if current := r.seats[runSeatKey(seat.runID, seat.seatID)]; current == seat && current.start == nil {
				delete(r.seats, runSeatKey(seat.runID, seat.seatID))
			}
		}
		r.mu.Unlock()
		r.changed()
	}
}

const rejectionLogInterval = time.Minute

type rejectionNote struct {
	at      time.Time
	skipped int
}

func (r *RunConnector) logRejection(offer *runcontrol.SeatOffer, reason, detail string, now time.Time) {
	key := offer.RunID + "/" + reason
	r.mu.Lock()
	if r.rejections == nil {
		r.rejections = map[string]rejectionNote{}
	}
	for other, note := range r.rejections {
		if now.Sub(note.at) > 2*rejectionLogInterval {
			delete(r.rejections, other)
		}
	}
	note, seen := r.rejections[key]
	if seen && now.Sub(note.at) < rejectionLogInterval {
		note.skipped++
		r.rejections[key] = note
		r.mu.Unlock()
		return
	}
	r.rejections[key] = rejectionNote{at: now}
	r.mu.Unlock()
	since := ""
	if note.skipped > 0 {
		since = fmt.Sprintf(" (%d more since the last line)", note.skipped)
	}
	log.Printf("reject seat offer %s of run %s: %s: %s%s", offer.OfferID, offer.RunID, reason, detail, since)
}

func (r *RunConnector) provisionSeats(offer *runcontrol.SeatOffer, expires time.Time) ([]*runSeat, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	existing := make([]*runSeat, 0, len(offer.Seats))
	for _, entry := range offer.Seats {
		if seat, ok := r.seats[runSeatKey(offer.RunID, entry.SeatID)]; ok && seat.offerID == offer.OfferID && seat.attemptID == entry.AttemptID {
			existing = append(existing, seat)
		}
	}
	if len(existing) == len(offer.Seats) {

		return existing, nil
	}
	if len(existing) > 0 {
		return nil, errors.New("part of this offer is already provisioned")
	}
	var seats []*runSeat
	var err error
	if offer.Locality != nil {
		for _, value := range r.localityValuesLocked(offer.Locality.Same) {
			if seats, err = r.placeOfferLocked(offer, expires, offer.Locality.Same, value); err == nil {
				break
			}
		}
	}
	if seats == nil {
		if seats, err = r.placeOfferLocked(offer, expires, "", ""); err != nil {
			return nil, err
		}
	}
	for _, seat := range seats {
		r.seats[runSeatKey(seat.runID, seat.seatID)] = seat
	}
	r.changed()
	return seats, nil
}

func (r *RunConnector) seatProvisioned(offer *runcontrol.SeatOffer, seats []*runSeat) runcontrol.SeatProvisioned {
	provisioned := make([]runcontrol.ProvisionedSeat, 0, len(seats))

	classes := r.reachabilityAccepted != nil && r.reachabilityAccepted()

	identities := classes && r.crossAccepted != nil && r.crossAccepted()
	type workerSnapshot struct {
		circuit  *runcontrol.SeatCircuit
		locality *runcontrol.SeatLocality
		class    string
	}
	snapshots := map[string]workerSnapshot{}
	for _, seat := range seats {
		snapshot, known := snapshots[seat.workerID]
		if !known {
			observation, ok := r.registry.Observation(seat.workerID)
			if ok {
				snapshot.circuit = seatCircuitOf(observation)
				if locality := r.policy.workerLocality(observation); locality != (runcontrol.SeatLocality{}) {
					snapshot.locality = &locality
				}
			}
			if classes {
				snapshot.class = r.seatReachability(observation, ok, snapshot.circuit)
			}
			if identities && ok && snapshot.circuit == nil && snapshot.class == actionrun.ReachabilityRelayOnly &&
				slices.Contains(observation.Capabilities, runseat.CircuitCrossCapability) {
				snapshot.circuit = seatIdentityOf(observation)
			}
			snapshots[seat.workerID] = snapshot
		}
		entry := runcontrol.ProvisionedSeat{SeatID: seat.seatID, AttemptID: seat.attemptID, WorkerID: seat.workerID,
			Circuit: snapshot.circuit, Locality: snapshot.locality, Reachability: snapshot.class}
		read := snapshot.class
		if read == "" {
			read = actionrun.ReachabilityRelayOnly
			if snapshot.circuit != nil {
				read = actionrun.ReachabilityDirect
			}
		}
		r.mu.Lock()
		if seat.reportedClass == "" {
			seat.reportedClass = read
		}
		if read == actionrun.ReachabilityDirect {
			if r.readDirect[seat.runID] == nil {
				r.readDirect[seat.runID] = map[string]bool{}
			}
			r.readDirect[seat.runID][seat.workerID] = true
		}
		r.mu.Unlock()
		if offer.Streams != nil {
			entry.LaneKey = r.lanePublicKey(seat.runID, seat.workerID)
		}
		provisioned = append(provisioned, entry)
	}
	return runcontrol.SeatProvisioned{Header: runHeader("seat_provisioned"), RunID: offer.RunID, OfferID: offer.OfferID,
		ProvisionedAt: timestamp(time.Now()), Seats: provisioned}
}

func (r *RunConnector) ReconcileAttempts() (attempts []actionrun.ReconcileAttempt) {
	defer r.contain("reconcile")
	r.mu.Lock()
	seats := make([]runSeat, 0, len(r.seats))
	for _, seat := range r.seats {
		seats = append(seats, *seat)
	}
	r.mu.Unlock()
	attempts = []actionrun.ReconcileAttempt{}
	for _, seat := range seats {
		status := "provisioning"
		if seat.start != nil {
			status = "acknowledged"
			if record, ok := r.tasks.Record(seat.workloadKey); ok && (record.State == dispatch.StateCommitted || record.State == dispatch.StateRunning) {
				status = "running"
			}
		}
		workerID := seat.workerID
		attempts = append(attempts, actionrun.ReconcileAttempt{RunID: seat.runID, AttemptID: seat.attemptID, Rank: seat.rank,
			WorkerID: &workerID, Status: status})
	}
	return attempts
}

func (r *RunConnector) CancelAttempts(ctx context.Context, runID string, attemptIDs []string, reason string) (outcomes map[string]string) {
	defer r.contain("action_cancel")
	outcomes = map[string]string{}
	r.mu.Lock()
	var stop []runSeat
	for _, seat := range r.seats {
		if seat.runID == runID && slices.Contains(attemptIDs, seat.attemptID) {
			stop = append(stop, *seat)
		}
	}
	r.mu.Unlock()
	for _, seat := range stop {
		outcomes[seat.attemptID] = "stopping"
		if seat.start == nil {
			outcomes[seat.attemptID] = "not_found"
		}
		r.stopSeat(ctx, seat.runID, seat.seatID, "action_cancel: "+reason)
	}
	return outcomes
}
