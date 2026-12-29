package runs

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	CapacityReportAuto = "auto"

	CapacityReportWorkers = "workers"

	CapacityReportSummary = "summary"
)

const capacityAlone = 0.95

func aloneAllowance(declared domain.Resources, ceiling actionrun.CapacityCeiling, h float64) domain.Resources {
	budget := healthBudget(declared, ceiling, h)
	if h <= 0 || h > 1 {
		h = 1
	}
	return domain.Resources{CPUMillis: max(budget.CPUMillis, scaled(declared.CPUMillis, h)),
		MemoryBytes:  max(budget.MemoryBytes, scaled(scaled(declared.MemoryBytes, capacityAlone), h)),
		ScratchBytes: max(budget.ScratchBytes, scaled(scaled(declared.ScratchBytes, capacityAlone), h)), GPUCount: declared.GPUCount}
}

func DefaultCapacityCeiling() actionrun.CapacityCeiling {
	return actionrun.CapacityCeiling{Memory: 0.8, VRAM: 0.8, Scratch: 0.9, CPU: 0.8}
}

func ParseCapacityCeiling(value string) (actionrun.CapacityCeiling, error) {
	ceiling := DefaultCapacityCeiling()
	for _, entry := range strings.Split(value, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		name, text, found := strings.Cut(entry, "=")
		share, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if !found || err != nil || math.IsNaN(share) {
			return ceiling, fmt.Errorf("%q is not resource=share (memory=0.8)", entry)
		}
		upper, target := 1.0, (*float64)(nil)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "memory":
			target = &ceiling.Memory
		case "vram":
			target = &ceiling.VRAM
		case "scratch":
			target = &ceiling.Scratch
		case "cpu":
			upper, target = 2.0, &ceiling.CPU
		default:
			return ceiling, fmt.Errorf("unknown resource %q (memory, vram, scratch, cpu)", name)
		}
		if share < 0.5 || share > upper {
			return ceiling, fmt.Errorf("%s=%v is outside 0.5..%v", name, share, upper)
		}
		*target = share
	}
	return ceiling, nil
}

func ParseCapacityReport(value string) (string, error) {
	switch value = strings.ToLower(strings.TrimSpace(value)); value {
	case "", CapacityReportAuto:
		return CapacityReportAuto, nil
	case CapacityReportWorkers, CapacityReportSummary:
		return value, nil
	}
	return "", fmt.Errorf("%q is not auto, workers or summary", value)
}

func (p ActionPolicy) capacityCeiling() actionrun.CapacityCeiling {
	if p.CapacityCeiling == (actionrun.CapacityCeiling{}) {
		return DefaultCapacityCeiling()
	}
	return p.CapacityCeiling
}

func (r *RunConnector) sharesWorkers() bool {
	return r.policy.CapacityReport != CapacityReportWorkers && r.sharedSeats != nil && r.sharedSeats()
}

func declaredCapacity(observation orchestrator.WorkerObservation) domain.Resources {
	if declared := observation.Declared; declared != nil && declared.Resources != (domain.Resources{}) {
		return declared.Resources
	}
	return observation.Total
}

func shareableOffer(serve bool, lanes bool) bool { return serve || lanes }

func (s *runSeat) shareable() bool { return shareableOffer(s.serve != nil, s.offerStreams != nil) }

type workerLoad struct {
	seats     int
	exclusive bool

	requests, unstarted domain.Resources
}

func (l workerLoad) add(resources domain.Resources, exclusive, started bool) workerLoad {
	l.seats++
	l.exclusive = l.exclusive || exclusive
	l.requests = l.requests.Add(resources)
	if !started {
		l.unstarted = l.unstarted.Add(resources)
	}
	return l
}

func (r *RunConnector) loadsLocked() map[string]workerLoad {
	loads := map[string]workerLoad{}
	for key, seat := range r.seats {

		loads[seat.workerID] = loads[seat.workerID].add(r.seatRequestLocked(key, seat), !seat.shareable(), seat.workloadKey != "")
	}
	if r.actionHeld != nil {
		for workerID := range r.actionHeld() {
			load := loads[workerID]
			load.exclusive = true
			loads[workerID] = load
		}
	}
	return loads
}

func (r *RunConnector) workerLoads() map[string]workerLoad {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loadsLocked()
}

func scaled(value int64, share float64) int64 { return int64(float64(value) * share) }

func capacityBudget(declared domain.Resources, ceiling actionrun.CapacityCeiling) domain.Resources {
	return domain.Resources{CPUMillis: scaled(declared.CPUMillis, ceiling.CPU), MemoryBytes: scaled(declared.MemoryBytes, ceiling.Memory),
		ScratchBytes: scaled(declared.ScratchBytes, ceiling.Scratch), GPUCount: declared.GPUCount}
}

func sharedRoom(declared domain.Resources, load workerLoad, ceiling actionrun.CapacityCeiling, h float64) domain.Resources {
	switch {
	case load.exclusive:
		return domain.Resources{}
	case load.seats == 0:
		return aloneAllowance(declared, ceiling, h)
	}
	return healthBudget(declared, ceiling, h).SubFloor(load.requests)
}

func withinFree(room, free domain.Resources) domain.Resources {
	return domain.Resources{CPUMillis: min(room.CPUMillis, free.CPUMillis), MemoryBytes: min(room.MemoryBytes, free.MemoryBytes),
		ScratchBytes: min(room.ScratchBytes, free.ScratchBytes), GPUCount: min(room.GPUCount, free.GPUCount)}
}

func roomTakes(room, seat domain.Resources) bool {
	return room.CPUMillis >= seat.CPUMillis && room.MemoryBytes >= seat.MemoryBytes &&
		room.ScratchBytes >= seat.ScratchBytes && room.GPUCount >= seat.GPUCount
}

func (r *RunConnector) takesSharedLocked(workerID, reservation string, capabilities []string, resources domain.Resources, gpu *actionrun.GPURequest,
	unstarted domain.Resources, load workerLoad) (domain.Resources, bool) {
	observation, ok := r.registry.Observation(workerID)
	if !ok || observation.NodeID == "" || gpuMismatch(gpu, observation.Total) ||
		!r.tasks.WorkerFits(workerID, reservation, capabilities, resources, unstarted) {
		return domain.Resources{}, false
	}
	if r.workerBlocked(workerID) {

		return domain.Resources{}, false
	}
	room := sharedRoom(declaredCapacity(observation), load, r.policy.capacityCeiling(), r.healthOf(workerID))
	return room, roomTakes(room, resources)
}

func (r *RunConnector) bestFitLocked(reservation string, capabilities []string, resources domain.Resources, gpu *actionrun.GPURequest, excluded []string,
	unstarted map[string]domain.Resources, loads map[string]workerLoad) (string, string, bool) {
	best, bestRoom, nodeID, found := "", domain.Resources{}, "", false
	for _, observation := range r.registry.Observations() {
		if slices.Contains(excluded, observation.WorkerID) {
			continue
		}
		room, ok := r.takesSharedLocked(observation.WorkerID, reservation, capabilities, resources, gpu, unstarted[observation.WorkerID],
			loads[observation.WorkerID])
		if !ok {
			continue
		}
		if !found || roomLess(room, observation.WorkerID, bestRoom, best) {
			best, bestRoom, nodeID, found = observation.WorkerID, room, observation.NodeID, true
		}
	}
	return best, nodeID, found
}

func roomLess(room domain.Resources, workerID string, other domain.Resources, otherID string) bool {
	switch {
	case room.MemoryBytes != other.MemoryBytes:
		return room.MemoryBytes < other.MemoryBytes
	case room.CPUMillis != other.CPUMillis:
		return room.CPUMillis < other.CPUMillis
	case room.ScratchBytes != other.ScratchBytes:
		return room.ScratchBytes < other.ScratchBytes
	}
	return workerID < otherID
}

type capacityWorker struct {
	workerID string
	idle     bool
	features []string
	declared domain.Resources

	room domain.Resources

	gpuModel string
	gpuVRAM  int64
	vram     int64
	site     string
	region   string

	reachability string

	health float64

	reservation string
}

func reportedRoom(declared domain.Resources, load workerLoad, ceiling actionrun.CapacityCeiling, h float64) domain.Resources {
	return healthBudget(declared, ceiling, h).SubFloor(load.requests)
}

func capacitySummary(workers []capacityWorker, runtimes []string, ceiling actionrun.CapacityCeiling) *actionrun.CapacitySummary {
	histogram := actionrun.CapacityHistogram{
		MemoryBytes: make([]int64, len(actionrun.CapacityByteBuckets)), VRAMBytes: make([]int64, len(actionrun.CapacityByteBuckets)),
		CPUMillis: make([]int64, len(actionrun.CapacityCPUBuckets)), MemoryBytesIdle: make([]int64, len(actionrun.CapacityByteBuckets)),
		VRAMBytesIdle: make([]int64, len(actionrun.CapacityByteBuckets)), CPUMillisIdle: make([]int64, len(actionrun.CapacityCPUBuckets)),
		GPUs: []actionrun.CapacityGPUHistogram{}}
	summary := &actionrun.CapacitySummary{Features: []string{}, Runtimes: []string{}, Ceiling: ceiling, Histogram: histogram,
		Rooms: []actionrun.CapacityRoom{}}
	if len(workers) > 0 {
		summary.Runtimes = slices.Clone(runtimes)
		summary.Features = slices.Clone(workers[0].features)
	}
	gpus := map[string]*actionrun.CapacityGPUHistogram{}
	totals := &summary.Totals
	for _, worker := range workers {
		summary.Workers.Available++
		countReachability(summary, worker.reachability)
		if worker.idle {
			summary.Workers.Idle++
		}
		summary.Features = slices.DeleteFunc(summary.Features, func(feature string) bool { return !slices.Contains(worker.features, feature) })
		budget := healthBudget(worker.declared, ceiling, worker.health)
		declaredVRAM := worker.declared.GPUCount * worker.gpuVRAM
		totals.CPUMillis = addTotal(totals.CPUMillis, worker.declared.CPUMillis, budget.CPUMillis, worker.room.CPUMillis)
		totals.MemoryBytes = addTotal(totals.MemoryBytes, worker.declared.MemoryBytes, budget.MemoryBytes, worker.room.MemoryBytes)
		totals.ScratchBytes = addTotal(totals.ScratchBytes, worker.declared.ScratchBytes, budget.ScratchBytes, worker.room.ScratchBytes)

		totals.VRAMBytes = addTotal(totals.VRAMBytes, declaredVRAM, declaredVRAM, worker.vram)
		totals.GPUs = addTotal(totals.GPUs, worker.declared.GPUCount, worker.declared.GPUCount, worker.room.GPUCount)
		countRoom(summary.Histogram.MemoryBytes, actionrun.CapacityByteBuckets, worker.room.MemoryBytes)
		countRoom(summary.Histogram.VRAMBytes, actionrun.CapacityByteBuckets, worker.vram)
		countRoom(summary.Histogram.CPUMillis, actionrun.CapacityCPUBuckets, worker.room.CPUMillis)
		if worker.idle {
			countRoom(summary.Histogram.MemoryBytesIdle, actionrun.CapacityByteBuckets, worker.room.MemoryBytes)
			countRoom(summary.Histogram.VRAMBytesIdle, actionrun.CapacityByteBuckets, worker.vram)
			countRoom(summary.Histogram.CPUMillisIdle, actionrun.CapacityCPUBuckets, worker.room.CPUMillis)
		}
		if worker.gpuModel != "" {
			gpu := gpus[worker.gpuModel]
			if gpu == nil {
				gpu = &actionrun.CapacityGPUHistogram{Model: worker.gpuModel, VRAMBytes: worker.gpuVRAM,
					Workers: make([]int64, len(actionrun.CapacityGPUBuckets))}
				gpus[worker.gpuModel] = gpu
			}
			gpu.VRAMBytes = min(gpu.VRAMBytes, worker.gpuVRAM)
			countRoom(gpu.Workers, actionrun.CapacityGPUBuckets, worker.room.GPUCount)
		}
	}
	for _, gpu := range gpus {
		summary.Histogram.GPUs = append(summary.Histogram.GPUs, *gpu)
	}

	sort.Slice(summary.Histogram.GPUs, func(i, j int) bool {
		a, b := summary.Histogram.GPUs[i], summary.Histogram.GPUs[j]
		if a.Workers[0] != b.Workers[0] {
			return a.Workers[0] > b.Workers[0]
		}
		return a.Model < b.Model
	})
	summary.Histogram.GPUs = summary.Histogram.GPUs[:min(len(summary.Histogram.GPUs), actionrun.MaxCapacityGPUModels)]

	summary.Health = healthSummary(workers)

	rooms := slices.Clone(workers)
	sort.Slice(rooms, func(i, j int) bool {
		if rooms[i].room.MemoryBytes != rooms[j].room.MemoryBytes {
			return rooms[i].room.MemoryBytes > rooms[j].room.MemoryBytes
		}
		return rooms[i].workerID < rooms[j].workerID
	})
	listed := map[string]bool{}
	for _, worker := range rooms[:min(len(rooms), actionrun.MaxCapacityRooms)] {
		summary.Rooms = append(summary.Rooms, capacityRoom(worker, runtimes))
		listed[worker.workerID] = true
	}

	gpuWorkers := slices.DeleteFunc(slices.Clone(workers), func(worker capacityWorker) bool {
		return listed[worker.workerID] || worker.room.GPUCount <= 0 || worker.gpuModel == ""
	})
	sort.Slice(gpuWorkers, func(i, j int) bool {
		left, right := min(gpuWorkers[i].room.GPUCount, 64), min(gpuWorkers[j].room.GPUCount, 64)
		if left != right {
			return left > right
		}
		return gpuWorkers[i].workerID < gpuWorkers[j].workerID
	})
	for _, worker := range gpuWorkers[:min(len(gpuWorkers), actionrun.MaxCapacityGPURooms)] {
		summary.GPURooms = append(summary.GPURooms, capacityRoom(worker, runtimes))
	}
	return summary
}

func reservedRooms(workers []capacityWorker, runtimes []string) []actionrun.CapacityRoom {
	sorted := slices.Clone(workers)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].reservation != sorted[j].reservation {
			return sorted[i].reservation < sorted[j].reservation
		}
		return sorted[i].workerID < sorted[j].workerID
	})
	var rooms []actionrun.CapacityRoom
	for _, worker := range sorted[:min(len(sorted), actionrun.MaxCapacityReservedRooms)] {
		rooms = append(rooms, capacityRoom(worker, runtimes))
	}
	return rooms
}

func capacityRoom(worker capacityWorker, runtimes []string) actionrun.CapacityRoom {
	room := actionrun.CapacityRoom{WorkerID: worker.workerID, Features: worker.features, Runtimes: slices.Clone(runtimes),
		CPUMillis: worker.room.CPUMillis, MemoryBytes: worker.room.MemoryBytes, ScratchBytes: worker.room.ScratchBytes,
		Idle: worker.idle, Site: worker.site, Region: worker.region, Reachability: worker.reachability, Reservation: worker.reservation}
	if worker.room.GPUCount > 0 && worker.gpuModel != "" {
		room.GPU = &actionrun.GPUCapability{Model: worker.gpuModel, Count: min(worker.room.GPUCount, 64), VRAMBytes: worker.gpuVRAM}
	}
	return room
}

func countReachability(summary *actionrun.CapacitySummary, class string) {
	if class == "" {
		return
	}
	if summary.Reachability == nil {
		summary.Reachability = &actionrun.CapacityReachability{}
	}
	switch class {
	case actionrun.ReachabilityDirect:
		summary.Reachability.Direct++
	case actionrun.ReachabilityPunchable:
		summary.Reachability.Punchable++
	default:
		summary.Reachability.RelayOnly++
	}
}

func countRoom(counts, bounds []int64, value int64) {
	for index, bound := range bounds {
		if value < bound {
			return
		}
		counts[index]++
	}
}

func addTotal(total actionrun.CapacityTotal, declared, budget, free int64) actionrun.CapacityTotal {
	budget, free = max(budget, 0), max(free, 0)
	return actionrun.CapacityTotal{Declared: total.Declared + max(declared, 0), Budget: total.Budget + budget,
		Free: total.Free + min(free, budget)}
}
