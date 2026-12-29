package runs

import (
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func headWorker(status string, capabilities []string, observedAt, now time.Time) bool {
	return status == "active" && slices.Contains(capabilities, runseat.ServeCapability) &&
		slices.Contains(capabilities, runseat.ServeHeadCapability) && !observedAt.IsZero() && now.Sub(observedAt) <= actionWorkerMaxAge
}

func offerHead(offer *runcontrol.SeatOffer) int {
	if offer.Serve == nil || offer.Streams == nil {
		return -1
	}
	return slices.IndexFunc(offer.Seats, func(seat runcontrol.OfferSeat) bool { return seat.Head })
}

func besideHead(head int, entry runcontrol.OfferSeat) bool {
	return head >= 0 && !entry.Head && entry.Shard != nil && entry.Shard.Shard == 0
}

func headRequest(offer *runcontrol.SeatOffer, entry runcontrol.OfferSeat) runcontrol.ResourceRequest {
	if entry.Resources != nil {
		return *entry.Resources
	}
	request := offer.Resources
	request.GPU = nil
	return request
}

func besideHeadGPU(shard, head *actionrun.GPURequest) (*actionrun.GPURequest, bool) {
	if head == nil || head.Count == 0 {
		return shard, true
	}
	if shard == nil {
		return head, true
	}
	merged := actionrun.GPURequest{Count: shard.Count + head.Count, MinVRAMBytes: max(shard.MinVRAMBytes, head.MinVRAMBytes)}
	switch {
	case len(shard.Models) == 0:
		merged.Models = head.Models
	case len(head.Models) == 0:
		merged.Models = shard.Models
	default:
		for _, shardModel := range shard.Models {
			for _, headModel := range head.Models {

				both := ""
				switch {
				case actionrun.GPUModelMatches(headModel, shardModel):
					both = headModel
				case actionrun.GPUModelMatches(shardModel, headModel):
					both = shardModel
				default:
					continue
				}
				if !slices.ContainsFunc(merged.Models, func(model string) bool { return strings.EqualFold(strings.TrimSpace(model), strings.TrimSpace(both)) }) {
					merged.Models = append(merged.Models, both)
				}
			}
		}
		if len(merged.Models) == 0 {
			return nil, false
		}
	}
	return &merged, true
}

func (r *RunConnector) pairLoadsLocked(loads map[string]workerLoad) map[string]workerLoad {
	paired := make(map[string]workerLoad, len(loads))
	for _, observation := range r.registry.Observations() {
		load := loads[observation.WorkerID]
		load.seats++
		paired[observation.WorkerID] = load
	}
	return paired
}

func headCapabilities(capabilities []string) []string {
	return append(slices.Clone(capabilities), runseat.ServeHeadCapability)
}
