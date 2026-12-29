package runs

import (
	"slices"
	"sort"
	"time"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func (a *ActionConnector) capability(now time.Time) actionrun.ActionCapability {
	return a.capabilityWith(now, a.classesOn())
}

func (a *ActionConnector) capabilityWith(now time.Time, classes bool) actionrun.ActionCapability {
	held := map[string]WorkerHold{}
	if a.run != nil {
		held = a.run.HeldWorkers()
	}
	freed := a.freedResources()
	observations := a.registry.Observations()
	sort.Slice(observations, func(i, j int) bool { return observations[i].WorkerID < observations[j].WorkerID })
	features := []string{}
	if a.run != nil {

		features = append(features, "action.exchange", runseat.Capability)
		if a.policy.Serve {
			features = append(features, actionrun.WorkerFeatureRunServe)
		}
		features = append(features, actionrun.WorkerFeatureRunStreams)

		if slices.ContainsFunc(observations, func(observation orchestrator.WorkerObservation) bool {
			return relayWorker(observation.Status, observation.Capabilities, observation.ObservedAt, now)
		}) {
			features = append(features, actionrun.FeatureRunRelay)
		}

		if classes && a.advertisesReverse() && a.run.reverseDial() {
			features = append(features, actionrun.FeatureRunCircuitReverse)
		}

		if classes && a.advertisesReverse() && a.advertisesRelays() && a.run.circuitRelays() {
			features = append(features, actionrun.FeatureRunCircuitRelay)
		}

		if slices.Contains(features, actionrun.FeatureRunCircuitReverse) && a.advertisesCross() && a.run.circuitCross() {
			features = append(features, actionrun.FeatureRunCircuitCross)
		}

		if a.advertisesSpread() {
			features = append(features, actionrun.FeatureRunSeatSpread)
		}

		if a.policy.Serve && a.advertisesGrants() && slices.ContainsFunc(observations, func(observation orchestrator.WorkerObservation) bool {
			return grantWorker(observation.Status, observation.Capabilities, observation.ObservedAt, now) &&
				a.run.servesNow(observation.WorkerID, observation.Capabilities)
		}) {
			features = append(features, actionrun.FeatureRunServeGrant)
		}

		if a.advertisesModelsGrants() && slices.ContainsFunc(observations, func(observation orchestrator.WorkerObservation) bool {
			return modelsGrantWorker(observation.Status, observation.Capabilities, observation.ObservedAt, now)
		}) {
			features = append(features, actionrun.FeatureRunModelsGrant)
		}
	}
	grants := slices.Contains(features, actionrun.FeatureRunServeGrant)
	modelsGrants := slices.Contains(features, actionrun.FeatureRunModelsGrant)
	workers := []actionrun.WorkerCapability{}
	for _, observation := range observations {
		hold, holding := held[observation.WorkerID]
		free := observation.Available.Add(freed[observation.WorkerID]).SubFloor(hold.Unstarted)
		workerFeatures := []string{}
		if a.run != nil && slices.Contains(observation.Capabilities, runseat.Capability) {
			workerFeatures = append(workerFeatures, actionrun.WorkerFeatureRunSeat)
			if a.policy.Serve && a.run.servesNow(observation.WorkerID, observation.Capabilities) {
				workerFeatures = append(workerFeatures, actionrun.WorkerFeatureRunServe)
			}
			if slices.Contains(observation.Capabilities, runseat.StreamsCapability) {
				workerFeatures = append(workerFeatures, actionrun.WorkerFeatureRunStreams)
			}
			if grants && slices.Contains(workerFeatures, actionrun.WorkerFeatureRunServe) &&
				slices.Contains(observation.Capabilities, runseat.ServeGrantCapability) {
				workerFeatures = append(workerFeatures, actionrun.WorkerFeatureRunServeGrant)
			}
			if modelsGrants && slices.Contains(observation.Capabilities, runseat.ModelsGrantCapability) {
				workerFeatures = append(workerFeatures, actionrun.WorkerFeatureRunModelsGrant)
			}
		}
		if len(workerFeatures) == 0 || observation.Status != "active" || a.registry.Reservation(observation.WorkerID) != "" ||
			(holding && (!hold.Lanes || !slices.Contains(workerFeatures, actionrun.WorkerFeatureRunStreams))) ||
			now.Sub(observation.ObservedAt) > actionWorkerMaxAge ||
			free.CPUMillis <= 0 || free.MemoryBytes <= 0 || free.ScratchBytes <= 0 || len(workers) == actionrun.MaxCapabilityWorkers {
			continue
		}
		locality := a.policy.workerLocality(observation)
		worker := actionrun.WorkerCapability{WorkerID: observation.WorkerID, Features: workerFeatures, Runtimes: a.policy.Runtimes,
			CPUMillis: free.CPUMillis, MemoryBytes: free.MemoryBytes, ScratchBytes: free.ScratchBytes, LaneSeats: holding,
			Site: locality.Site, Region: locality.Region}
		if classes {
			worker.Reachability = a.run.workerReachability(observation)
		}
		if total := observation.Total; free.GPUCount > 0 && total.GPUModel != "" && total.GPUVRAMBytes > 0 {
			worker.GPU = &actionrun.GPUCapability{Model: total.GPUModel, Count: free.GPUCount, VRAMBytes: total.GPUVRAMBytes}
			if !slices.Contains(features, "gpu") {
				features = append(features, "gpu")
			}
		}
		workers = append(workers, worker)
	}

	return actionrun.ActionCapability{Header: header("action_capability", ""), Sequence: now.UnixMilli(),
		ReportedAt: timestamp(now), Runtimes: a.policy.Runtimes, Features: features,
		AcceptedTrustLevels: a.policy.TrustLevels, MaxConcurrentActions: a.maxConcurrent(), Workers: workers}
}

func (a *ActionConnector) capabilityReport(now time.Time) actionrun.ActionCapability {
	return a.capabilityReportWith(now, a.classesOn())
}

func (a *ActionConnector) capabilityReportWith(now time.Time, classes bool) actionrun.ActionCapability {
	capability := a.capabilityWith(now, classes)
	if a.run == nil || !a.reportsSummary() {
		return capability
	}
	capability.Workers = []actionrun.WorkerCapability{}
	capability.Features = append(capability.Features, actionrun.FeatureRunSeatShared)

	if a.advertisesHeads() && slices.ContainsFunc(a.registry.Observations(), func(observation orchestrator.WorkerObservation) bool {
		return headWorker(observation.Status, observation.Capabilities, observation.ObservedAt, now) &&
			a.run.servesNow(observation.WorkerID, observation.Capabilities)
	}) {
		capability.Features = append(capability.Features, actionrun.FeatureRunServeHead)
	}

	reserved := a.advertisesReserved()
	if reserved {
		capability.Features = append(capability.Features, actionrun.FeatureRunSeatReserved)
	}
	capability.Capacity = a.capacity(now, capability.Runtimes, slices.Contains(capability.Features, actionrun.FeatureRunServeHead),
		slices.Contains(capability.Features, actionrun.FeatureRunServeGrant), slices.Contains(capability.Features, actionrun.FeatureRunModelsGrant), classes, reserved)
	if (capability.Capacity.Totals.GPUs.Declared > 0 || slices.ContainsFunc(capability.Capacity.ReservedRooms, func(room actionrun.CapacityRoom) bool {
		return room.GPU != nil
	})) && !slices.Contains(capability.Features, "gpu") {
		capability.Features = append(capability.Features, "gpu")
	}
	return capability
}

func (a *ActionConnector) capacity(now time.Time, runtimes []string, heads, grants, modelsGrants, classes, reserved bool) *actionrun.CapacitySummary {
	loads := a.run.workerLoads()
	freed := a.freedResources()
	ceiling := a.policy.capacityCeiling()
	observations := a.registry.Observations()
	sort.Slice(observations, func(i, j int) bool { return observations[i].WorkerID < observations[j].WorkerID })
	workers, reservedWorkers := []capacityWorker{}, []capacityWorker{}
	for _, observation := range observations {
		load := loads[observation.WorkerID]
		reservation := a.registry.Reservation(observation.WorkerID)
		if load.exclusive || !slices.Contains(observation.Capabilities, runseat.Capability) || observation.Status != "active" ||
			now.Sub(observation.ObservedAt) > actionWorkerMaxAge || (reservation != "" && !reserved) {
			continue
		}
		features := []string{actionrun.WorkerFeatureRunSeat}
		if a.policy.Serve && a.run.servesNow(observation.WorkerID, observation.Capabilities) {
			features = append(features, actionrun.WorkerFeatureRunServe)
		}
		if slices.Contains(observation.Capabilities, runseat.StreamsCapability) {
			features = append(features, actionrun.WorkerFeatureRunStreams)
		}
		if heads && slices.Contains(observation.Capabilities, runseat.ServeHeadCapability) &&
			slices.Contains(features, actionrun.WorkerFeatureRunServe) && slices.Contains(features, actionrun.WorkerFeatureRunStreams) {

			features = append(features, actionrun.WorkerFeatureRunServeHead)
		}
		if grants && slices.Contains(observation.Capabilities, runseat.ServeGrantCapability) &&
			slices.Contains(features, actionrun.WorkerFeatureRunServe) {

			features = append(features, actionrun.WorkerFeatureRunServeGrant)
		}
		if modelsGrants && slices.Contains(observation.Capabilities, runseat.ModelsGrantCapability) {

			features = append(features, actionrun.WorkerFeatureRunModelsGrant)
		}
		free := observation.Available.Add(freed[observation.WorkerID]).SubFloor(load.unstarted)
		declared := declaredCapacity(observation)
		h := a.run.healthOf(observation.WorkerID)
		worker := capacityWorker{workerID: observation.WorkerID, idle: load.seats == 0, features: features, declared: declared,
			room: withinFree(reportedRoom(declared, load, ceiling, h), free), health: h}
		if a.run.workerBlocked(observation.WorkerID) {

			worker.room = domain.Resources{}
		}
		if total := observation.Total; declared.GPUCount > 0 && total.GPUModel != "" && total.GPUVRAMBytes > 0 {

			worker.gpuModel, worker.gpuVRAM = total.GPUModel, total.GPUVRAMBytes
			worker.vram = worker.room.GPUCount * total.GPUVRAMBytes
		} else {
			worker.declared.GPUCount, worker.room.GPUCount = 0, 0
		}
		locality := a.policy.workerLocality(observation)
		worker.site, worker.region = locality.Site, locality.Region
		if classes {
			worker.reachability = a.run.workerReachability(observation)
		}
		if reservation != "" {
			worker.reservation = reservation
			reservedWorkers = append(reservedWorkers, worker)
			continue
		}
		workers = append(workers, worker)
	}
	summary := capacitySummary(workers, runtimes, ceiling)
	if classes && summary.Reachability == nil {
		summary.Reachability = &actionrun.CapacityReachability{}
	}
	summary.ReservedRooms = reservedRooms(reservedWorkers, runtimes)
	return summary
}

func gpuMismatch(gpu *actionrun.GPURequest, total domain.Resources) bool {
	if gpu == nil {
		return false
	}
	if len(gpu.Models) > 0 && !slices.ContainsFunc(gpu.Models, func(wanted string) bool { return actionrun.GPUModelMatches(total.GPUModel, wanted) }) {
		return true
	}
	return total.GPUVRAMBytes < gpu.MinVRAMBytes
}

func (a *ActionConnector) freedResources() map[string]domain.Resources {
	freed := map[string]domain.Resources{}
	for _, record := range a.tasks.Records() {
		if record.Spec.Kind != domain.KindRunSeat || record.Result == nil {
			continue
		}
		if observation, ok := a.registry.Observation(record.WorkerID); ok && record.Result.CompletedAt.After(observation.ObservedAt) {
			freed[record.WorkerID] = freed[record.WorkerID].Add(record.Spec.Resources)
		}
	}
	return freed
}
