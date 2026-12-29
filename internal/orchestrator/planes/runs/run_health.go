package runs

import (
	"log"
	"time"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	healthForget = 30 * time.Minute

	failureSettle = 30 * time.Second
)

type workerHealth struct {
	h float64

	changedAt, pressureAt, pressureIncidentAt time.Time

	sampledAt, measuredAt, detectedAt, startedAt time.Time
	missed                                       bool

	memory int64

	memoryPressureSince, cpuPressureSince, cpuOverSince time.Time

	ooms, limitOOMs, unreadOOMs map[string]int64
	hostOOM                     int64
	oomKilled                   map[string]bool

	pending  []seatFailure
	failures []time.Time

	over                    bool
	reclaimedAt, criticalAt time.Time
	blocked                 bool
}

type seatFailure struct {
	attempt string
	at      time.Time
}

func newWorkerHealth(now, observedAt time.Time) *workerHealth {
	return &workerHealth{h: 1, changedAt: now, startedAt: now, measuredAt: observedAt, ooms: map[string]int64{},
		limitOOMs: map[string]int64{}, unreadOOMs: map[string]int64{}, oomKilled: map[string]bool{}}
}

func (h *workerHealth) incident(workerID, cause string, now time.Time, tuning CapacityTuning) {
	before := h.h
	h.h = max(tuning.HealthFloor, h.h*tuning.HealthIncident)
	h.changedAt = now
	logHealth(workerID, before, h.h, cause)
}

func (h *workerHealth) recover(workerID string, now time.Time, tuning CapacityTuning) bool {
	since := h.changedAt
	if h.pressureAt.After(since) {
		since = h.pressureAt
	}
	if h.h >= 1 || now.Sub(since) < minutes(tuning.HealthStableMinutes) {
		return false
	}
	before := h.h
	h.h, h.changedAt = min(1, h.h+tuning.HealthRecovery), now
	logHealth(workerID, before, h.h, "stable")
	return true
}

func logHealth(workerID string, before, after float64, cause string) {
	log.Printf("Worker %s health %.2f -> %.2f: %s", workerID, before, after, cause)
}

func (r *RunConnector) healthOf(workerID string) float64 {
	if r == nil || r.capacity == nil {
		return 1
	}
	r.capacity.mu.Lock()
	defer r.capacity.mu.Unlock()
	if health := r.capacity.workers[workerID]; health != nil {
		return health.h
	}
	return 1
}

func (r *RunConnector) workerBlocked(workerID string) bool {
	if r == nil || r.capacity == nil || !r.sharesWorkers() {
		return false
	}
	r.capacity.mu.Lock()
	defer r.capacity.mu.Unlock()
	health := r.capacity.workers[workerID]
	return health != nil && health.blocked
}

func (r *RunConnector) noteSeatFailure(seatKey, workerID, workloadID, attemptID string) {
	if r.capacity == nil {
		return
	}
	r.capacity.mu.Lock()
	defer r.capacity.mu.Unlock()
	health := r.capacity.workers[workerID]
	if health == nil {

		return
	}
	if measure := r.capacity.seats[seatKey]; measure != nil && measure.seenAt.Before(health.startedAt) {
		return
	}
	health.pending = append(health.pending, seatFailure{attempt: workloadID + "/" + attemptID, at: time.Now()})
}

func (h *workerHealth) settleFailures(workerID string, now time.Time, tuning CapacityTuning) bool {
	waiting := h.pending[:0]
	for _, failure := range h.pending {
		switch {
		case now.Sub(failure.at) < failureSettle:
			waiting = append(waiting, failure)
		case !h.oomKilled[failure.attempt]:
			h.failures = append(h.failures, failure.at)
		}
	}
	h.pending = waiting
	window := minutes(tuning.SeatFailureMinutes)
	recent := h.failures[:0]
	for _, at := range h.failures {
		if now.Sub(at) < window {
			recent = append(recent, at)
		}
	}
	h.failures = recent
	if int64(len(h.failures)) < tuning.SeatFailures {
		return false
	}
	h.failures = nil
	h.incident(workerID, "seat failures", now, tuning)
	return true
}

func workerUsage(usage *domain.Usage, excluded map[string]bool) (memory, cpu int64) {
	for _, workload := range usage.Workloads {
		if !workload.Ended && !excluded[workload.WorkloadID+"/"+workload.AttemptID] {
			memory += workload.MemoryBytes
			cpu += workload.CPUMillis
		}
	}
	return memory, cpu
}

func (h *workerHealth) observeHealth(workerID string, usage *domain.Usage, budget, declared domain.Resources,
	excluded map[string]bool, now time.Time, tuning CapacityTuning) bool {
	first := h.sampledAt.IsZero()
	h.sampledAt = usage.SampledAt
	memory, cpu := workerUsage(usage, excluded)

	previous := h.memory
	if first {
		previous = memory
	}
	h.memory = memory
	memoryUnder := memory <= budget.MemoryBytes
	cpuUnder := cpu <= min(budget.CPUMillis, declared.CPUMillis)
	before := h.h

	global, killed := false, int64(0)
	for _, workload := range usage.Workloads {
		key := workload.WorkloadID + "/" + workload.AttemptID
		seen, known := h.ooms[key]
		if known || !first {
			kills := max(0, workload.OOMKills-seen)
			killed += kills
			if kills > 0 {
				h.oomKilled[key] = true
			}
			unread := max(0, workload.UnreadOOMKills-h.unreadOOMs[key])
			if workload.LimitOOMs != nil && kills-unread > max(0, *workload.LimitOOMs-h.limitOOMs[key]) {
				global = true
			}
		}
		h.ooms[key] = max(seen, workload.OOMKills)
		h.unreadOOMs[key] = max(h.unreadOOMs[key], workload.UnreadOOMKills)
		if workload.LimitOOMs != nil {
			h.limitOOMs[key] = max(h.limitOOMs[key], *workload.LimitOOMs)
		}
	}
	if len(h.ooms) > 4*domain.MaxUsageWorkloads {

		live := map[string]bool{}
		for _, workload := range usage.Workloads {
			live[workload.WorkloadID+"/"+workload.AttemptID] = true
		}
		for key := range h.ooms {
			if !live[key] {
				delete(h.ooms, key)
				delete(h.limitOOMs, key)
				delete(h.unreadOOMs, key)
				delete(h.oomKilled, key)
			}
		}
	}
	if host := usage.Host; host != nil {
		if !first && host.OOMKills-h.hostOOM > killed {
			global = true
		}
		h.hostOOM = max(h.hostOOM, host.OOMKills)
	}
	if global && previous <= budget.MemoryBytes {
		h.incident(workerID, "an OOM kill outside a seat's limit, under budget", now, tuning)
	}

	var pressure *domain.Pressure
	if usage.Host != nil {
		pressure = usage.Host.Pressure
	}
	window := minutes(tuning.PressureMinutes)
	sustained := func(since *time.Time, above bool) bool {
		if above {
			h.pressureAt = now
		}
		switch {
		case !above:
			*since = time.Time{}
		case since.IsZero():
			*since = now
		case now.Sub(*since) >= window:
			*since = now
			return true
		}
		return false
	}
	memoryPressure := sustained(&h.memoryPressureSince, pressure != nil && pressure.Memory.SomeAvg60 > tuning.PressureMemory)
	cpuPressure := sustained(&h.cpuPressureSince, pressure != nil && pressure.CPU.SomeAvg60 > tuning.PressureCPU)
	switch {
	case memoryPressure && memoryUnder:
		h.incident(workerID, "sustained memory pressure under budget", now, tuning)
		h.pressureIncidentAt = now
	case cpuPressure && cpuUnder:
		h.incident(workerID, "sustained CPU pressure under budget", now, tuning)
		h.pressureIncidentAt = now
	}
	return h.h != before
}

func (h *workerHealth) observeHeartbeat(workerID string, late, holding, outage bool, now time.Time, tuning CapacityTuning) bool {
	switch {
	case !late:
		h.missed = false
	case !h.missed && holding:
		h.missed = true
		if outage {
			return false
		}
		h.incident(workerID, "missed heartbeats", now, tuning)
		return true
	}
	return false
}

func lateObservation(observation orchestrator.WorkerObservation, now time.Time, tuning CapacityTuning) bool {
	return now.Sub(observation.ObservedAt) > seconds(tuning.HeartbeatGapSeconds)
}

func healthBudget(declared domain.Resources, ceiling actionrun.CapacityCeiling, h float64) domain.Resources {
	if h <= 0 || h > 1 {
		h = 1
	}
	budget := capacityBudget(declared, ceiling)
	return domain.Resources{CPUMillis: scaled(budget.CPUMillis, h), MemoryBytes: scaled(budget.MemoryBytes, h),
		ScratchBytes: scaled(budget.ScratchBytes, h), GPUCount: budget.GPUCount}
}

func healthSummary(workers []capacityWorker) *actionrun.CapacityHealth {
	if len(workers) == 0 {
		return nil
	}
	lowest, sum := 1.0, 0.0
	for _, worker := range workers {
		h := worker.health
		if h <= 0 || h > 1 {
			h = 1
		}
		h = max(h, actionrun.MinCapacityHealth)
		lowest, sum = min(lowest, h), sum+h
	}
	mean := max(sum/float64(len(workers)), lowest)
	return &actionrun.CapacityHealth{Min: lowest, Mean: mean}
}
