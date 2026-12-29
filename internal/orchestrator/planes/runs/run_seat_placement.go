package runs

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (r *RunConnector) localityValuesLocked(label string) []string {
	memory := map[string]int64{}
	for _, observation := range r.registry.Observations() {
		value := r.workerLocalityValue(observation, label)
		if value != "" {
			memory[value] += observation.Available.MemoryBytes
		}
	}
	values := make([]string, 0, len(memory))
	for value := range memory {
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool {
		if memory[values[i]] != memory[values[j]] {
			return memory[values[i]] > memory[values[j]]
		}
		return values[i] < values[j]
	})
	return values
}

func (r *RunConnector) workerLocalityValue(observation orchestrator.WorkerObservation, label string) string {
	locality := r.policy.workerLocality(observation)
	if label == "site" {
		return locality.Site
	}
	return locality.Region
}

func (r *RunConnector) placeOfferLocked(offer *runcontrol.SeatOffer, expires time.Time, label, value string) ([]*runSeat, error) {
	links := r.offerLinksLocked(offer)
	seats, err := r.placeOfferPassLocked(offer, expires, label, value, links, true, "")
	if err == nil || links == nil {
		return seats, err
	}
	if seats, err = r.placeOfferPassLocked(offer, expires, label, value, links, false, ""); err == nil || !links.strict || links.exchange ||
		!strings.HasPrefix(err.Error(), pairUnreachable) {
		return seats, err
	}

	total := offerResources(offer)
	for _, observation := range r.registry.Observations() {
		if !observation.Available.Fits(total) {
			continue
		}
		if alone, aloneErr := r.placeOfferPassLocked(offer, expires, label, value, links, false, observation.WorkerID); aloneErr == nil {
			return alone, nil
		}
	}

	if _, capacityErr := r.placeOfferPassLocked(offer, expires, label, value, nil, false, ""); capacityErr != nil {
		return nil, capacityErr
	}
	return nil, err
}

func offerResources(offer *runcontrol.SeatOffer) domain.Resources {
	head := offerHead(offer)
	var total domain.Resources
	for index, entry := range offer.Seats {
		if index == head {
			total = total.Add(seatResources(headRequest(offer, entry)))
			continue
		}
		request, _ := shardRequest(offer.Resources, entry.Shard)
		total = total.Add(seatResources(request))
	}
	return total
}

func (r *RunConnector) placeOfferPassLocked(offer *runcontrol.SeatOffer, expires time.Time, label, value string, links *offerLinks,
	directFirst bool, only string) ([]*runSeat, error) {
	lanes := offer.Streams != nil

	shared := r.sharesWorkers() && shareableOffer(offer.Serve != nil, lanes)
	loads := r.loadsLocked()
	excluded := []string{}

	unstarted := map[string]domain.Resources{}

	var spread []string
	for _, seat := range r.seats {
		switch {
		case shared && !seat.shareable(), !shared && (!lanes || seat.offerStreams == nil):
			excluded = append(excluded, seat.workerID)
		case seat.workloadKey == "":
			unstarted[seat.workerID] = unstarted[seat.workerID].Add(seatResources(seat.resources))
		}
		if offer.SpreadKey != "" && seat.spreadKey == offer.SpreadKey && seat.runID != offer.RunID && !slices.Contains(spread, seat.workerID) {
			spread = append(spread, seat.workerID)
		}
	}
	if r.actionHeld != nil {
		for workerID := range r.actionHeld() {
			excluded = append(excluded, workerID)
		}
	}

	open := r.outsideReservationLocked(offer.Reservation)
	if offer.Serve != nil {

		for _, observation := range r.registry.Observations() {
			if servesThroughRelay(observation.Capabilities) && !r.serveRelayUpLocked(observation.WorkerID) {
				excluded = append(excluded, observation.WorkerID)
			}
		}
	}
	if label != "" || only != "" {
		for _, observation := range r.registry.Observations() {
			if (label != "" && r.workerLocalityValue(observation, label) != value) || (only != "" && observation.WorkerID != only) {
				excluded = append(excluded, observation.WorkerID)
			}
		}
	}
	capabilities := []string{runseat.Capability}
	if offer.Serve != nil {

		capabilities = append(capabilities, runseat.ServeCapability)
	}
	if grantServe(offer.Serve) {

		capabilities = append(capabilities, runseat.ServeGrantCapability)
	}
	if offer.HubAccess == runcontrol.ModelHubAccessGrant {

		capabilities = append(capabilities, runseat.ModelsGrantCapability)
	}
	if offer.Streams != nil {

		capabilities = append(capabilities, runseat.StreamsCapability)
	}
	if exchange := r.exchange[offer.RunID]; exchange != nil && exchange.crossLinks {

		capabilities = append(capabilities, runseat.CircuitCrossCapability)
	}
	seats := make([]*runSeat, 0, len(offer.Seats))

	var used, chosen []string
	nodes := map[string]string{}

	head, headWorkerID := offerHead(offer), ""
	for index, entry := range offer.Seats {
		if index == head {
			continue
		}
		request, gpu := shardRequest(offer.Resources, entry.Shard)
		resources := seatResources(request)
		seatCapabilities, fit, seatLoads := capabilities, resources, loads
		pair := besideHead(head, entry)
		var headResources domain.Resources
		if pair {
			headSeat := headRequest(offer, offer.Seats[head])
			merged, served := besideHeadGPU(gpu, headSeat.GPU)
			if !served {
				return nil, fmt.Errorf("no GPU model serves both seat %s and its head", entry.SeatID)
			}
			headResources = seatResources(headSeat)
			gpu, seatCapabilities, fit = merged, headCapabilities(capabilities), resources.Add(headResources)
			if shared {

				seatLoads = r.pairLoadsLocked(loads)
			}
		}
		workerID, nodeID, ok := "", "", false
		for _, candidate := range used {
			observation, _ := r.registry.Observation(candidate)
			if shared {
				if _, fits := r.takesSharedLocked(candidate, offer.Reservation, seatCapabilities, fit, gpu, unstarted[candidate],
					seatLoads[candidate]); fits {
					workerID, nodeID, ok = candidate, nodes[candidate], true
					break
				}
			} else if !gpuMismatch(gpu, observation.Total) &&
				r.tasks.WorkerFits(candidate, offer.Reservation, seatCapabilities, fit, unstarted[candidate]) {
				workerID, nodeID, ok = candidate, nodes[candidate], true
				break
			}
		}
		pick := func(skip []string) (string, string, bool) {
			if shared {
				return r.bestFitLocked(offer.Reservation, seatCapabilities, fit, gpu, skip, unstarted, seatLoads)
			}
			return r.placeSeatLocked(offer.Reservation, seatCapabilities, fit, gpu, skip, unstarted)
		}

		place := func(skip []string) (string, string, bool) {
			for _, avoid := range placeOrder(open, spread) {
				if workerID, nodeID, found := pick(slices.Concat(skip, avoid)); found {
					return workerID, nodeID, true
				}
			}
			return "", "", false
		}
		var unlinked []string
		switch {
		case ok:
		case links != nil:

			var homes []string
			if lanes {
				unlinked, homes = links.exclusions(used)
			} else {
				unlinked, homes = links.exclusions(chosen)
			}
			if directFirst {
				workerID, nodeID, ok = place(slices.Concat(excluded, unlinked, homes))
			}
			if !ok {
				workerID, nodeID, ok = place(slices.Concat(excluded, unlinked))
			}
		default:
			workerID, nodeID, ok = place(excluded)
		}
		if !ok && len(unlinked) > 0 {

			if _, _, fits := place(excluded); fits {
				return nil, links.unreachable(entry.SeatID, len(seats), len(offer.Seats))
			}
		}
		if !ok {
			return nil, fmt.Errorf("no free Worker for seat %s (%d of %d placed)", entry.SeatID, len(seats), len(offer.Seats))
		}
		if shared {
			loads[workerID] = loads[workerID].add(resources, false, false)
			if pair {

				loads[workerID] = loads[workerID].add(headResources, false, false)
			}
		}
		if lanes {
			if !slices.Contains(used, workerID) {
				used, nodes[workerID] = append(used, workerID), nodeID
			}
			unstarted[workerID] = unstarted[workerID].Add(fit)
		} else {

			excluded, chosen = append(excluded, workerID), append(chosen, workerID)
		}
		if besideHead(head, entry) {
			headWorkerID = workerID
		}
		seats = append(seats, r.offeredSeat(offer, entry, expires, workerID, nodeID, request))
	}
	if head >= 0 {
		if headWorkerID == "" {
			return nil, fmt.Errorf("the head seat %s is offered without its shard 0", offer.Seats[head].SeatID)
		}
		seat := r.offeredSeat(offer, offer.Seats[head], expires, headWorkerID, nodes[headWorkerID], headRequest(offer, offer.Seats[head]))
		seat.head = true

		seats = slices.Insert(seats, head, seat)
	}
	return seats, nil
}

func (r *RunConnector) outsideReservationLocked(reservation string) []string {
	if reservation == "" {
		return nil
	}
	outside, reserved := []string{}, false
	for _, observation := range r.registry.Observations() {
		if r.registry.Reservation(observation.WorkerID) == reservation {
			reserved = true
		} else {
			outside = append(outside, observation.WorkerID)
		}
	}
	if !reserved {
		return nil
	}
	return outside
}

func placeOrder(open, spread []string) [][]string {
	order := [][]string{}
	if len(open) > 0 && len(spread) > 0 {
		order = append(order, slices.Concat(open, spread))
	}
	if len(open) > 0 {
		order = append(order, open)
	}
	if len(spread) > 0 {
		order = append(order, spread)
	}
	return append(order, nil)
}

func (r *RunConnector) offeredSeat(offer *runcontrol.SeatOffer, entry runcontrol.OfferSeat, expires time.Time, workerID, nodeID string,
	request runcontrol.ResourceRequest) *runSeat {
	return &runSeat{runID: offer.RunID, seatID: entry.SeatID, offerID: offer.OfferID, groupID: offer.GroupID,
		role: offer.Role, lifetime: offer.Lifetime, runtime: offer.Runtime, trustLevel: offer.TrustLevel,
		executionID: entry.ExecutionID, attemptID: entry.AttemptID, attempt: entry.Attempt, rank: entry.Rank,
		workerID: workerID, nodeID: nodeID, resources: request, slots: offer.Slots, offerExpiresAt: expires,
		leaseExpiresAt: time.Now().Add(runcontrol.LeaseSeconds * time.Second), invocations: map[string]string{},
		serve: offer.Serve, ticket: entry.ServeTicket, shard: entry.Shard, offerStreams: offer.Streams, spreadKey: offer.SpreadKey}
}

func shardRequest(request runcontrol.ResourceRequest, shard *runcontrol.OfferShard) (runcontrol.ResourceRequest, *actionrun.GPURequest) {
	if shard == nil || shard.Bytes == 0 {
		return request, request.GPU
	}
	request.MemoryBytes += shard.Bytes
	if request.GPU == nil {
		return request, nil
	}
	gpu := *request.GPU
	gpu.MinVRAMBytes = max(gpu.MinVRAMBytes, (shard.Bytes+gpu.Count-1)/gpu.Count)
	request.GPU = &gpu
	return request, &gpu
}

func (r *RunConnector) placeSeatLocked(reservation string, capabilities []string, resources domain.Resources, gpu *actionrun.GPURequest,
	excluded []string, unstarted map[string]domain.Resources) (string, string, bool) {
	skipped := slices.Clone(excluded)
	best, bestNode, bestFree, found := "", "", int64(0), false
	for {
		placement, err := r.tasks.SelectWorkerFor(reservation, capabilities, resources, skipped)
		if err != nil {
			return best, bestNode, found
		}
		skipped = append(skipped, placement.WorkerID)
		observation, _ := r.registry.Observation(placement.WorkerID)
		extra, held := unstarted[placement.WorkerID]
		if gpuMismatch(gpu, observation.Total) || observation.NodeID == "" || (held && !r.tasks.WorkerFits(placement.WorkerID, reservation, capabilities, resources, extra)) {
			continue
		}
		if resources.GPUCount == 0 {
			return placement.WorkerID, placement.NodeID, true
		}
		if free := observation.Available.GPUCount - extra.GPUCount; !found || free < bestFree {
			best, bestNode, bestFree, found = placement.WorkerID, placement.NodeID, free, true
		}
	}
}

func seatResources(request runcontrol.ResourceRequest) domain.Resources {
	gpuCount := int64(0)
	if request.GPU != nil {
		gpuCount = request.GPU.Count
	}
	return actionResources(request.CPUMillis, request.MemoryBytes, request.ScratchBytes, gpuCount)
}
