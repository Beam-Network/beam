package runs

import (
	"context"
	"log"
	"sort"
	"time"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	memberLeftCapacityReclaimed = "capacity_reclaimed"
	reclaimStopReason           = memberLeftCapacityReclaimed
	reclaimGrace                = 30
)

type capacityActions struct {
	resizes  map[string]runseat.SeatResize
	reclaims []seatView
	changed  bool
}

func (r *RunConnector) capacityTick(ctx context.Context) {
	if r.capacity == nil {
		return
	}
	now := time.Now()
	views := r.views()
	observations := map[string]orchestrator.WorkerObservation{}
	for _, observation := range r.registry.Observations() {
		observations[observation.WorkerID] = observation
	}
	actions := r.capacity.tick(now, r.policy.capacityTuning(), r.policy.capacityCeiling(), views, observations, r.sharesWorkers())
	for _, view := range views {
		if resize, ok := actions.resizes[view.key]; ok {
			resize := resize
			r.forward(ctx, view.runID, view.seatID, runseat.Message{Type: runseat.MessageSeatResize, SeatResize: &resize})
		}
	}
	for _, view := range actions.reclaims {
		r.reclaimSeat(ctx, view)
	}
	if actions.changed || len(actions.resizes) > 0 || len(actions.reclaims) > 0 {
		r.changed()
	}
}

func (m *capacityModel) tick(now time.Time, tuning CapacityTuning, ceiling actionrun.CapacityCeiling, views []seatView,
	observations map[string]orchestrator.WorkerObservation, gate bool) capacityActions {
	m.mu.Lock()
	defer m.mu.Unlock()
	actions := capacityActions{resizes: map[string]runseat.SeatResize{}}
	live := map[string]bool{}
	byWorker := map[string][]seatView{}
	for _, view := range views {
		live[view.key] = true
		measure := m.seats[view.key]
		if measure == nil || measure.workerID != view.workerID {
			measure = &seatMeasure{workerID: view.workerID, seenAt: now}
			m.seats[view.key] = measure
		}
		if view.serving && measure.servingSince.IsZero() {
			measure.servingSince = now
		}
		if !gate || view.stopping {

			measure.relocateAt = time.Time{}
		}
		if !gate && measure.request != nil && view.started && !view.stopping {

			measure.request, measure.resize, measure.resizedAt = nil, runseat.SeatResize{}, time.Time{}
			actions.resizes[view.key] = estimateResize(view.estimate)
		}
		byWorker[view.workerID] = append(byWorker[view.workerID], view)
	}
	for key := range m.seats {
		if !live[key] {
			delete(m.seats, key)
		}
	}

	for workerID, observation := range observations {
		if observation.Usage == nil {
			continue
		}
		health := m.workers[workerID]
		var detectedAt time.Time
		if observation.Declared != nil {
			detectedAt = observation.Declared.DetectedAt
		}
		if health != nil && !health.detectedAt.IsZero() && !detectedAt.IsZero() && !detectedAt.Equal(health.detectedAt) {

			health = nil
			actions.changed = true
		}
		if health == nil {
			health = newWorkerHealth(now, observation.ObservedAt)
			m.workers[workerID] = health
		}
		health.detectedAt = detectedAt
		if observation.ObservedAt.After(health.measuredAt) {
			health.measuredAt = observation.ObservedAt
		}
	}
	for workerID, health := range m.workers {
		if now.Sub(health.measuredAt) > healthForget {
			delete(m.workers, workerID)
			actions.changed = true
		}
	}

	late, holding := 0, 0
	for workerID := range m.workers {
		if observation, ok := observations[workerID]; ok && len(byWorker[workerID]) > 0 {
			holding++
			if lateObservation(observation, now, tuning) {
				late++
			}
		}
	}
	outage := holding >= 2 && 2*late > holding
	for workerID, health := range m.workers {
		observation, ok := observations[workerID]
		if !ok {
			continue
		}
		seats := byWorker[workerID]
		if health.observeHeartbeat(workerID, lateObservation(observation, now, tuning), len(seats) > 0, outage, now, tuning) {
			actions.changed = true
		}
		declared := declaredCapacity(observation)

		stopping := map[string]bool{}
		for _, view := range seats {
			if view.stopping {
				stopping[view.workloadID+"/"+view.attemptID] = true
			}
		}
		usage := observation.Usage
		fresh := usage != nil && usage.SampledAt.After(health.sampledAt)
		if fresh {
			if health.observeHealth(workerID, usage, healthBudget(declared, ceiling, health.h), declared, stopping, now, tuning) {
				actions.changed = true
			}
			workloads := map[string]domain.WorkloadUsage{}
			for _, workload := range usage.Workloads {
				workloads[workload.WorkloadID+"/"+workload.AttemptID] = workload
			}
			for _, view := range seats {
				if workload, ok := workloads[view.workloadID+"/"+view.attemptID]; ok && view.started {
					m.seats[view.key].observe(workload, view.serving)
				}
			}
		}
		if health.settleFailures(workerID, now, tuning) {
			actions.changed = true
		}
		if health.recover(workerID, now, tuning) {
			actions.changed = true
		}
		blocked := health.blocked
		health.blocked = false
		if !gate {
			health.over = false
			if blocked {
				actions.changed = true
			}
			continue
		}
		if usage != nil {
			m.rightSize(now, tuning, observation, seats, actions.resizes)
		}
		actions.reclaims = append(actions.reclaims, m.reclaim(now, tuning, workerID, health, usage, fresh, declared, ceiling,
			seats, views, stopping)...)
		if health.blocked != blocked {
			actions.changed = true
		}
	}
	return actions
}

func (m *capacityModel) rightSize(now time.Time, tuning CapacityTuning, observation orchestrator.WorkerObservation, seats []seatView,
	resizes map[string]runseat.SeatResize) {
	host := hostCPUMillis(observation)
	for _, view := range seats {
		measure := m.seats[view.key]
		if !view.serve || !view.started || view.stopping || !measure.warm(now, tuning) {
			continue
		}
		request, resize := measure.rightSized(view.estimate, host, tuning)
		measure.vram = multiplied(measure.vramPeak, tuning.VRAMRequest)
		if !measure.resizeDue(resize, now) {
			continue
		}
		if measure.request == nil {
			log.Printf("serve seat %s/%s right-sized after its warm-up: memory %d -> %d bytes, CPU %d -> %d m (limits %d bytes, %d m)",
				view.runID, view.seatID, view.estimate.MemoryBytes, request.MemoryBytes, view.estimate.CPUMillis, request.CPUMillis,
				resize.MemoryLimitBytes, resize.CPULimitMillis)
		}
		measure.request, measure.resize, measure.resizedAt = &request, resize, now
		resizes[view.key] = resize
	}
}

func (m *capacityModel) reclaim(now time.Time, tuning CapacityTuning, workerID string, health *workerHealth, usage *domain.Usage,
	fresh bool, declared domain.Resources, ceiling actionrun.CapacityCeiling, seats, all []seatView, stopping map[string]bool) []seatView {
	var stop []seatView
	active := []seatView{}
	reclaiming := false
	for _, view := range seats {
		switch {
		case view.started && !view.stopping:
			active = append(active, view)
		case view.reclaimed:
			reclaiming = true
		}
	}

	sort.Slice(active, func(i, j int) bool {
		a, b := m.seats[active[i].key], m.seats[active[j].key]
		if !a.seenAt.Equal(b.seenAt) {
			return a.seenAt.After(b.seenAt)
		}
		return active[i].key > active[j].key
	})

	pressured := !health.pressureIncidentAt.IsZero() && now.Sub(health.pressureIncidentAt) < minutes(tuning.PressureCooldownMinutes)
	if fresh {
		health.over = m.overBudget(now, health, usage, declared, ceiling, active, stopping, tuning)
		if !health.over && !pressured {

			for _, view := range active {
				m.seats[view.key].relocateAt = time.Time{}
			}
		}
	}

	flagged := false
	for _, view := range active {
		measure := m.seats[view.key]
		if measure.relocateAt.IsZero() {
			continue
		}
		replaced := false
		for _, other := range all {
			if other.key != view.key && other.workerID != view.workerID && other.runID == view.runID && other.role == view.role &&
				other.serving && !other.stopping && m.seats[other.key] != nil && m.seats[other.key].seenAt.After(measure.relocateAt) {
				replaced = true
				break
			}
		}
		if replaced || now.Sub(measure.relocateAt) >= minutes(tuning.RelocateMinutes) {
			measure.relocateAt = time.Time{}
			health.reclaimedAt = now
			stop = append(stop, view)
			continue
		}
		flagged = true
	}
	if fresh && (health.over || pressured) && len(stop) == 0 {
		memory, cpu := workerUsage(usage, stopping)
		if !flagged && now.Sub(health.reclaimedAt) >= minutes(tuning.ReclaimGapMinutes) {

			for _, view := range active {
				if measure := m.seats[view.key]; view.serve && !view.lanes && measure.relocateAt.IsZero() {
					measure.relocateAt, flagged = now, true
					log.Printf("Worker %s over its budget or under pressure (memory %d, CPU %d m, h %.2f): serve seat %s/%s flagged relocate",
						workerID, memory, cpu, health.h, view.runID, view.seatID)
					break
				}
			}
		}
		critical := usage.Host != nil && usage.Host.Pressure != nil && usage.Host.Pressure.Memory.FullAvg10 > tuning.CriticalMemoryFull
		if critical && health.over && now.Sub(health.criticalAt) >= seconds(tuning.CriticalGapSeconds) {

			for _, view := range active {
				if view.lanes {
					health.criticalAt = now
					log.Printf("Worker %s under critical memory pressure (PSI full avg10 %.1f %%): lane seat %s/%s reclaimed",
						workerID, usage.Host.Pressure.Memory.FullAvg10, view.runID, view.seatID)
					stop = append(stop, view)
					break
				}
			}
		}
	}
	health.blocked = health.over || pressured || flagged || reclaiming || len(stop) > 0
	return stop
}

func (m *capacityModel) overBudget(now time.Time, health *workerHealth, usage *domain.Usage, declared domain.Resources,
	ceiling actionrun.CapacityCeiling, active []seatView, stopping map[string]bool, tuning CapacityTuning) bool {
	limit := healthBudget(declared, ceiling, health.h)
	lone := len(active) == 1
	if lone {

		limit = aloneAllowance(declared, ceiling, health.h)
	}
	var requests domain.Resources
	for _, view := range active {
		measure := m.seats[view.key]
		request := view.estimate
		if measure.request != nil {
			request = *measure.request
		}
		requests.MemoryBytes += min(request.MemoryBytes, max(view.estimate.MemoryBytes, measure.memoryPeak))
		requests.CPUMillis += min(request.CPUMillis, max(view.estimate.CPUMillis, measure.cpuPeak))
	}
	memory, cpu := workerUsage(usage, stopping)
	cpuOver := false
	switch {
	case cpu <= limit.CPUMillis:
		health.cpuOverSince = time.Time{}
	case health.cpuOverSince.IsZero():
		health.cpuOverSince = now
	default:
		cpuOver = now.Sub(health.cpuOverSince) >= minutes(tuning.PressureMinutes)
	}
	cpuRequestsOver := requests.CPUMillis > limit.CPUMillis
	if lone && health.cpuPressureSince.IsZero() {

		cpuOver, cpuRequestsOver = false, false
	}
	return len(active) > 0 && (memory > limit.MemoryBytes || cpuOver || requests.MemoryBytes > limit.MemoryBytes || cpuRequestsOver)
}

func estimateResize(estimate domain.Resources) runseat.SeatResize {
	cpu := max(estimate.CPUMillis, minCPURequest)
	return runseat.SeatResize{CPUMillis: cpu, MemoryBytes: estimate.MemoryBytes, MemoryLimitBytes: max(estimate.MemoryBytes, 16<<20),
		CPULimitMillis: max(1000, (cpu+999)/1000*1000)}
}

func (r *RunConnector) relocating(key string) bool {
	if r.capacity == nil || !r.sharesWorkers() {
		return false
	}
	r.capacity.mu.Lock()
	defer r.capacity.mu.Unlock()
	measure := r.capacity.seats[key]
	return measure != nil && !measure.relocateAt.IsZero()
}

func (r *RunConnector) reclaimSeat(ctx context.Context, view seatView) {
	r.mu.Lock()
	seat, ok := r.liveSeat(view.runID, view.seatID)
	if !ok || seat.attemptID != view.attemptID {
		r.mu.Unlock()
		return
	}
	seat.stopReason = reclaimStopReason
	seat.stopAt = time.Now().Add(reclaimGrace*time.Second + runStopMargin)
	seat.status = "draining"
	seat.signals++
	stop := &runcontrol.SeatStop{HostHeader: runcontrol.HostHeader{Type: "seat_stop", SchemaVersion: runcontrol.MemberHostSchemaVersion,
		MessageID: newMessageID(), RunID: seat.runID}, SeatID: seat.seatID, Reason: "evicted", GraceSeconds: reclaimGrace}
	signal := runseat.Signal{RunID: seat.runID, SeatID: seat.seatID, AttemptID: seat.attemptID, Sequence: seat.signals,
		AckThrough: r.ackThroughLocked(seat), Message: &runseat.Message{Type: runseat.MessageSeatStop, SeatStop: stop}}
	target := *seat
	r.mu.Unlock()
	log.Printf("reclaim seat %s/%s on Worker %s (capacity_reclaimed)", view.runID, view.seatID, view.workerID)
	r.goSafe("signal", func() { r.sendSignal(ctx, target, signal, 1) })
}

func (r *RunConnector) reclaimedReason() string {
	if r.sharesWorkers() {
		return memberLeftCapacityReclaimed
	}
	return "stopped"
}
