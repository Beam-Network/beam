package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

var relayRuntimeRetry = 5 * time.Second

type runRelay struct {
	runID, relayID   string
	workerID, nodeID string
	workloadKey      string

	runtime *runcontrol.SeatEndpoint
	acked   bool

	released bool

	workerPair  bool
	usageSeen   runseat.RelayUsageReport
	usageSentAt time.Time
	usageSent   runseat.RelayUsageReport
}

func (r *RunConnector) relayWorkerLocked(now time.Time, workerPair bool) (workerID, nodeID string, found bool) {
	hosted := map[string]int{}
	for _, relay := range r.relays {
		hosted[relay.workerID]++
	}
	observations := r.registry.Observations()
	sort.Slice(observations, func(i, j int) bool {
		if hosted[observations[i].WorkerID] != hosted[observations[j].WorkerID] {
			return hosted[observations[i].WorkerID] < hosted[observations[j].WorkerID]
		}
		return observations[i].WorkerID < observations[j].WorkerID
	})
	for _, observation := range observations {

		if relayWorker(observation.Status, observation.Capabilities, observation.ObservedAt, now) &&
			r.registry.Reservation(observation.WorkerID) == "" &&
			(!workerPair || slices.Contains(observation.Capabilities, runseat.CircuitRelayCapability)) {
			return observation.WorkerID, observation.NodeID, true
		}
	}
	return "", "", false
}

func relayWorker(status string, capabilities []string, observedAt, now time.Time) bool {
	return status == "active" && slices.Contains(capabilities, runseat.RelayCapability) && !observedAt.IsZero() && now.Sub(observedAt) <= actionWorkerMaxAge
}

func (r *RunConnector) handleRelayOffer(ctx context.Context, offer *runcontrol.RelayOffer) {
	now := time.Now()
	expiresAt, err := time.Parse(time.RFC3339Nano, offer.ExpiresAt)
	if err != nil || !expiresAt.After(now) {
		r.rejectRelay(ctx, offer, "policy_refused", "the relay's expires_at is not ahead")
		return
	}
	payload := runseat.Relay{RunID: offer.RunID, RelayID: offer.RelayID, ExpiresAt: expiresAt, Workers: len(offer.Workers) > 0}
	ends := offer.Agents
	for _, end := range offer.Workers {

		ends = append(ends, runcontrol.RelayAgent{AgentID: end.SeatID, Ticket: end.Ticket})
	}
	for _, agent := range ends {
		ticketExpiry, err := time.Parse(time.RFC3339Nano, agent.Ticket.ExpiresAt)
		if err != nil {
			r.rejectRelay(ctx, offer, "policy_refused", "a relay ticket's expires_at is unreadable")
			return
		}
		payload.Agents = append(payload.Agents, runseat.RelayAgent{AgentID: agent.AgentID, TicketSHA256: agent.Ticket.SHA256, ExpiresAt: ticketExpiry})
	}
	if err := payload.Validate(now); err != nil {
		r.rejectRelay(ctx, offer, "policy_refused", err.Error())
		return
	}
	if strings.HasPrefix(offer.RelayID, "rlsv_") {

		r.rejectRelay(ctx, offer, "policy_refused", "relay ids starting with rlsv_ are reserved")
		return
	}
	r.mu.Lock()
	if relay := r.relays[offer.RelayID]; relay != nil {

		relay.workerPair = relay.workerPair || len(offer.Workers) > 0
		runtime := relay.runtime
		if runtime != nil {
			relay.acked = false
		}
		r.mu.Unlock()
		if runtime != nil {
			r.announceRelay(offer.RelayID, *runtime)
		}
		return
	}
	workerID, nodeID, found := r.relayWorkerLocked(now, len(offer.Workers) > 0)
	if !found {
		r.mu.Unlock()
		r.rejectRelay(ctx, offer, "no_capacity", "no live Worker of this orchestrator relays these pairs (run.relay, circuit.relay for Worker pairs)")
		return
	}
	relay := &runRelay{runID: offer.RunID, relayID: offer.RelayID, workerID: workerID, nodeID: nodeID, workerPair: len(offer.Workers) > 0}
	r.relays[offer.RelayID] = relay
	r.mu.Unlock()
	encoded, err := json.Marshal(payload)
	if err == nil {
		spec := domain.Spec{
			WorkloadID: "relay_" + offer.RelayID, AttemptID: "a1", Kind: domain.KindRunRelay, Class: domain.ClassService,
			Source:               domain.Source{System: runseat.SourceSystem, Reference: runseat.RelayReference(offer.RunID, offer.RelayID)},
			RequiredCapabilities: []string{runseat.RelayCapability},
			Lease:                domain.Lease{OfferExpiresAt: now.Add(30 * time.Second), AssignmentExpiresAt: expiresAt},
			Security:             domain.SecurityPolicy{TrustProfile: "run-engine-relay"},
			Payload:              encoded,
		}
		r.mu.Lock()
		relay.workloadKey = spec.Key()
		r.mu.Unlock()
		_, err = r.tasks.Dispatch(ctx, dispatch.DispatchRequest{Source: dispatch.SourceRun, ExternalID: spec.Key(), Spec: spec,
			WorkerID: workerID, NodeID: nodeID})
	}
	if err != nil {
		r.mu.Lock()
		if r.relays[offer.RelayID] == relay {
			delete(r.relays, offer.RelayID)
		}
		r.mu.Unlock()
		r.rejectRelay(ctx, offer, "no_capacity", fmt.Sprintf("Worker %s refused the relay: %v", workerID, err))
		return
	}
	log.Printf("relay %s of run %s dispatched to Worker %s", offer.RelayID, offer.RunID, workerID)
}

func (r *RunConnector) rejectRelay(ctx context.Context, offer *runcontrol.RelayOffer, reason, detail string) {
	text := clip(detail, 512)
	log.Printf("refuse relay %s of run %s: %s: %s", offer.RelayID, offer.RunID, reason, text)
	ctx, cancel := context.WithTimeout(ctx, actionAckDeadline+5*time.Second)
	defer cancel()
	value, err := r.request(ctx, "relay_offer_rejected", runcontrol.RelayOfferRejected{Header: runHeader("relay_offer_rejected"),
		RunID: offer.RunID, RelayID: offer.RelayID, Reason: reason, Detail: &text})
	if err != nil {
		log.Printf("send relay_offer_rejected of %s: %v", offer.RelayID, err)
		return
	}
	if ack := value.(*runcontrol.RelayOfferRejectedAck); !ack.Accepted {
		log.Printf("relay_offer_rejected of %s refused: %s", offer.RelayID, ack.Error.Code)
	}
}

func (r *RunConnector) deliverRelayProgress(record dispatch.Record, progress domain.Progress) {
	r.deliverRelayUsage(record, progress)
	encoded := progress.Outputs[runseat.RelayProgressRuntime]
	if encoded == "" {
		return
	}
	var runtime runcontrol.SeatEndpoint
	if err := json.Unmarshal([]byte(encoded), &runtime); err != nil || runtime.Protocol != runcontrol.RunRelaysProtocol {
		log.Printf("ignore relay runtime of %s: %v", record.Spec.Source.Reference, err)
		return
	}
	_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
	r.mu.Lock()
	relay := r.relays[relayID]
	if relay == nil || relay.workloadKey != record.WorkloadKey || relay.released || (relay.runtime != nil && *relay.runtime == runtime) {
		r.mu.Unlock()
		return
	}
	latest := runtime
	relay.runtime, relay.acked = &latest, false
	r.mu.Unlock()
	r.announceRelay(relayID, latest)
}

func (r *RunConnector) deliverRelayUsage(record dispatch.Record, progress domain.Progress) {
	usage, ok := relayUsageOf(progress.Outputs)
	if !ok {
		return
	}
	_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
	r.mu.Lock()
	relay := r.relays[relayID]
	if relay != nil && relay.workerPair && relay.workloadKey == record.WorkloadKey {
		relay.usageSeen = usage
	}
	due := relay != nil && relay.workerPair && !relay.released && relay.workloadKey == record.WorkloadKey && usage != relay.usageSent &&
		time.Since(relay.usageSentAt) >= relayUsageInterval
	if due {
		relay.usageSent, relay.usageSentAt = usage, time.Now()
	}
	runID := ""
	if relay != nil {
		runID = relay.runID
	}
	r.mu.Unlock()
	if due {
		r.goSafe("relay_usage", func() { r.sendRelayUsage(runID, relayID, usage, nil) })
	}
}

func (r *RunConnector) announceRelay(relayID string, runtime runcontrol.SeatEndpoint) {
	r.goSafe("relay", func() {
		for {
			r.mu.Lock()
			relay := r.relays[relayID]
			live := relay != nil && !relay.released && !relay.acked && relay.runtime != nil && *relay.runtime == runtime
			runID := ""
			if live {
				runID = relay.runID
			}
			r.mu.Unlock()
			if !live {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), actionAckDeadline+5*time.Second)
			value, err := r.request(ctx, "relay_provisioned", runcontrol.RelayProvisioned{Header: runHeader("relay_provisioned"),
				RunID: runID, RelayID: relayID, ProvisionedAt: timestamp(time.Now()), Runtime: runtime})
			cancel()
			if err == nil {
				ack := value.(*runcontrol.RelayProvisionedAck)
				if ack.Accepted {
					r.mu.Lock()
					if relay := r.relays[relayID]; relay != nil && relay.runtime != nil && *relay.runtime == runtime {
						relay.acked = true
					}
					r.mu.Unlock()
					log.Printf("relay %s of run %s announced: %s (expires %s)", relayID, runID, runtime.BaseURL, runtime.ExpiresAt)
					return
				}

				log.Printf("relay %s of run %s refused: %s; stopping it", relayID, runID, ack.Error.Code)
				r.stopRelay(context.Background(), relayID, "relay refused: "+ack.Error.Code)
				return
			}
			log.Printf("send relay_provisioned of %s: %v", relayID, err)
			time.Sleep(relayRuntimeRetry)
		}
	})
}

func (r *RunConnector) handleRelayRelease(ctx context.Context, release *runcontrol.RelayRelease) {
	r.stopRelay(ctx, release.RelayID, "relay released")
}

func (r *RunConnector) stopRelay(ctx context.Context, relayID, reason string) {
	r.mu.Lock()
	relay := r.relays[relayID]
	if relay == nil {
		r.mu.Unlock()
		return
	}
	relay.released = true
	workloadKey := relay.workloadKey
	r.mu.Unlock()
	record, found := r.tasks.Record(workloadKey)
	if !found || recordEnded(record) {
		r.mu.Lock()
		if r.relays[relayID] == relay {
			delete(r.relays, relayID)
		}
		r.mu.Unlock()
		return
	}
	r.stopRecord(ctx, record, reason)
}

func (r *RunConnector) deliverRelayResult(record dispatch.Record, result domain.Result) {
	_, relayID, _ := strings.Cut(record.Spec.Source.Reference, "/")
	r.mu.Lock()
	relay := r.relays[relayID]
	if relay != nil && relay.workloadKey == record.WorkloadKey {
		delete(r.relays, relayID)
	}
	r.mu.Unlock()
	if relay != nil && relay.workerPair {

		usage, ok := relayUsageOf(result.Outputs)
		if !ok {
			r.mu.Lock()
			usage, ok = relay.usageSeen, !relay.usageSeen.StartedAt.IsZero()
			r.mu.Unlock()
		}
		if ok {
			ended := time.Now()
			r.goSafe("relay_usage", func() { r.sendRelayUsage(relay.runID, relayID, usage, &ended) })
		}
	}
	if relay != nil && !relay.released {
		log.Printf("relay %s ended on Worker %s before its release: %s", relayID, record.WorkerID, fallback(result.ErrorMessage, string(result.State)))
	}
	log.Printf("relay %s ended: %s bytes relayed", relayID, fallback(result.Outputs[runseat.RelayResultBytes], "0"))
}

func (r *RunConnector) adoptRelays() {
	for _, record := range r.tasks.Records() {
		if record.Source != dispatch.SourceRun || record.Spec.Kind != domain.KindRunRelay || recordEnded(record) {
			continue
		}
		var relay runseat.Relay
		if json.Unmarshal(record.Spec.Payload, &relay) != nil || relay.Serve != nil {
			continue
		}
		r.mu.Lock()
		if r.relays[relay.RelayID] == nil {
			r.relays[relay.RelayID] = &runRelay{runID: relay.RunID, relayID: relay.RelayID, workerID: record.WorkerID,
				nodeID: record.Spec.Identity.NodeID, workloadKey: record.WorkloadKey, workerPair: relay.Workers}
		}
		r.mu.Unlock()
	}
}
