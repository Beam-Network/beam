package runs

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

type CapacityTuning struct {
	WarmupMinutes float64
	WarmupCalls   int64

	MemoryRequest float64
	VRAMRequest   float64
	MemoryLimit   float64
	CPUBurst      float64

	HealthIncident      float64
	HealthFloor         float64
	HealthRecovery      float64
	HealthStableMinutes float64

	PressureMemory  float64
	PressureCPU     float64
	PressureMinutes float64

	PressureCooldownMinutes float64
	HeartbeatGapSeconds     float64
	SeatFailures            int64
	SeatFailureMinutes      float64

	ReclaimGapMinutes  float64
	RelocateMinutes    float64
	CriticalMemoryFull float64
	CriticalGapSeconds float64
}

func DefaultCapacityTuning() CapacityTuning {
	return CapacityTuning{WarmupMinutes: 10, WarmupCalls: 50, MemoryRequest: 1.15, VRAMRequest: 1.1, MemoryLimit: 1.5, CPUBurst: 2,
		HealthIncident: 0.75, HealthFloor: 0.25, HealthRecovery: 0.05, HealthStableMinutes: 60,
		PressureMemory: 10, PressureCPU: 40, PressureMinutes: 2, PressureCooldownMinutes: 10, HeartbeatGapSeconds: 30, SeatFailures: 2, SeatFailureMinutes: 60,
		ReclaimGapMinutes: 10, RelocateMinutes: 10, CriticalMemoryFull: 5, CriticalGapSeconds: 60}
}

func ParseCapacityTuning(value string) (CapacityTuning, error) {
	tuning := DefaultCapacityTuning()
	floats := map[string]struct {
		target   *float64
		min, max float64
	}{
		"warmup_minutes": {&tuning.WarmupMinutes, 0, 24 * 60}, "memory_request": {&tuning.MemoryRequest, 1, 4},
		"vram_request": {&tuning.VRAMRequest, 1, 4}, "memory_limit": {&tuning.MemoryLimit, 1, 8}, "cpu_burst": {&tuning.CPUBurst, 1, 16},
		"health_incident": {&tuning.HealthIncident, 0.01, 1}, "health_floor": {&tuning.HealthFloor, 0.25, 1},
		"health_recovery": {&tuning.HealthRecovery, 0, 1}, "health_stable_minutes": {&tuning.HealthStableMinutes, 1, 7 * 24 * 60},
		"pressure_memory": {&tuning.PressureMemory, 0, 100}, "pressure_cpu": {&tuning.PressureCPU, 0, 100},
		"pressure_minutes":          {&tuning.PressureMinutes, 0.25, 24 * 60},
		"pressure_cooldown_minutes": {&tuning.PressureCooldownMinutes, 0, 24 * 60}, "heartbeat_gap_seconds": {&tuning.HeartbeatGapSeconds, 15, 3600},
		"seat_failure_minutes": {&tuning.SeatFailureMinutes, 1, 24 * 60}, "reclaim_gap_minutes": {&tuning.ReclaimGapMinutes, 0, 24 * 60},
		"relocate_minutes": {&tuning.RelocateMinutes, 0, 24 * 60}, "critical_memory_full": {&tuning.CriticalMemoryFull, 0, 100},
		"critical_gap_seconds": {&tuning.CriticalGapSeconds, 0, 3600},
	}
	integers := map[string]*int64{"warmup_calls": &tuning.WarmupCalls, "seat_failures": &tuning.SeatFailures}
	for _, entry := range strings.Split(value, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		name, text, found := strings.Cut(entry, "=")
		name, text = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(text)
		if !found {
			return tuning, fmt.Errorf("%q is not key=value (warmup_minutes=10)", entry)
		}
		if target, ok := integers[name]; ok {
			number, err := strconv.ParseInt(text, 10, 64)
			if err != nil || number < 1 || number > 1_000_000 {
				return tuning, fmt.Errorf("%s=%s is not a count within 1..1000000", name, text)
			}
			*target = number
			continue
		}
		bound, ok := floats[name]
		if !ok {
			names := make([]string, 0, len(floats)+len(integers))
			for key := range floats {
				names = append(names, key)
			}
			for key := range integers {
				names = append(names, key)
			}
			slices.Sort(names)
			return tuning, fmt.Errorf("unknown setting %q (%s)", name, strings.Join(names, ", "))
		}
		number, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(number) || number < bound.min || number > bound.max {
			return tuning, fmt.Errorf("%s=%s is outside %v..%v", name, text, bound.min, bound.max)
		}
		*bound.target = number
	}
	return tuning, nil
}

func (p ActionPolicy) capacityTuning() CapacityTuning {
	if p.CapacityTuning == (CapacityTuning{}) {
		return DefaultCapacityTuning()
	}
	return p.CapacityTuning
}

func minutes(value float64) time.Duration { return time.Duration(value * float64(time.Minute)) }
func seconds(value float64) time.Duration { return time.Duration(value * float64(time.Second)) }

const (
	seatCPUSamples = 128

	minCPURequest = 100

	resizeRefresh = 30 * time.Minute
	resizeStep    = 0.05
)

type capacityModel struct {
	mu      sync.Mutex
	seats   map[string]*seatMeasure
	workers map[string]*workerHealth
}

func newCapacityModel() *capacityModel {
	return &capacityModel{seats: map[string]*seatMeasure{}, workers: map[string]*workerHealth{}}
}

type seatMeasure struct {
	workerID string

	seenAt time.Time

	servingSince time.Time
	calls        int64

	memory, memoryPeak, vramPeak, cpuPeak int64
	cpu                                   []int64

	request   *domain.Resources
	vram      int64
	resize    runseat.SeatResize
	resizedAt time.Time

	relocateAt time.Time
}

type seatView struct {
	key, runID, seatID, role, offerID string
	workerID, workloadID, attemptID   string
	serve, lanes, started, serving    bool

	stopping, reclaimed bool
	estimate            domain.Resources
}

func (r *RunConnector) views() []seatView {
	r.mu.Lock()
	defer r.mu.Unlock()
	views := make([]seatView, 0, len(r.seats))
	for key, seat := range r.seats {
		views = append(views, seatView{key: key, runID: seat.runID, seatID: seat.seatID, role: seat.role, offerID: seat.offerID,
			workerID: seat.workerID, workloadID: seat.executionID, attemptID: seat.attemptID, serve: seat.serve != nil,
			lanes: seat.offerStreams != nil, started: seat.start != nil && seat.workloadKey != "",
			serving:  seat.start != nil && (seat.status == "ready" || seat.status == "idle" || seat.status == "busy"),
			stopping: seat.stopReason != "", reclaimed: seat.stopReason == reclaimStopReason, estimate: seatResources(seat.resources)})
	}
	return views
}

func (r *RunConnector) seatRequestLocked(key string, seat *runSeat) domain.Resources {
	estimate := seatResources(seat.resources)
	if r.capacity == nil {
		return estimate
	}
	r.capacity.mu.Lock()
	defer r.capacity.mu.Unlock()
	if measure := r.capacity.seats[key]; measure != nil && measure.request != nil && measure.workerID == seat.workerID {
		return *measure.request
	}
	return estimate
}

func (r *RunConnector) noteCalls(runID, seatID, value string) {
	calls, err := strconv.ParseInt(value, 10, 64)
	if r.capacity == nil || err != nil || calls < 0 {
		return
	}
	r.capacity.mu.Lock()
	if measure := r.capacity.seats[runSeatKey(runID, seatID)]; measure != nil {
		measure.calls = max(measure.calls, calls)
	}
	r.capacity.mu.Unlock()
}

func (m *seatMeasure) observe(usage domain.WorkloadUsage, serving bool) {
	m.memory = usage.MemoryBytes
	m.memoryPeak = max(m.memoryPeak, usage.MemoryPeakBytes, usage.MemoryBytes)
	m.vramPeak = max(m.vramPeak, usage.VRAMBytes)
	m.cpuPeak = max(m.cpuPeak, usage.CPUMillis)
	if serving {
		m.cpu = append(m.cpu, usage.CPUMillis)
		if len(m.cpu) > seatCPUSamples {
			m.cpu = m.cpu[len(m.cpu)-seatCPUSamples:]
		}
	}
}

func (m *seatMeasure) warm(now time.Time, tuning CapacityTuning) bool {
	return !m.servingSince.IsZero() && m.memoryPeak > 0 && len(m.cpu) > 0 &&
		(now.Sub(m.servingSince) >= minutes(tuning.WarmupMinutes) || m.calls >= tuning.WarmupCalls)
}

func p95(samples []int64) int64 {
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	return sorted[max(0, int(math.Ceil(0.95*float64(len(sorted))))-1)]
}

func multiplied(value int64, factor float64) int64 { return int64(math.Ceil(float64(value) * factor)) }

func (m *seatMeasure) rightSized(estimate domain.Resources, hostCPUMillis int64, tuning CapacityTuning) (domain.Resources, runseat.SeatResize) {
	request := estimate
	request.MemoryBytes = multiplied(m.memoryPeak, tuning.MemoryRequest)
	request.CPUMillis = max(p95(m.cpu), minCPURequest)
	burst := multiplied(request.CPUMillis, tuning.CPUBurst)
	if hostCPUMillis > 0 {
		burst = min(burst, hostCPUMillis)
	}
	resize := runseat.SeatResize{CPUMillis: request.CPUMillis, MemoryBytes: request.MemoryBytes,
		MemoryLimitBytes: max(estimate.MemoryBytes, multiplied(m.memoryPeak, tuning.MemoryLimit), request.MemoryBytes),
		CPULimitMillis:   max(burst, 1000, (estimate.CPUMillis+999)/1000*1000)}
	return request, resize
}

func (m *seatMeasure) resizeDue(resize runseat.SeatResize, now time.Time) bool {
	if m.resizedAt.IsZero() || now.Sub(m.resizedAt) >= resizeRefresh {
		return true
	}
	moved := func(a, b int64) bool { return math.Abs(float64(a-b)) > resizeStep*float64(max(b, 1)) }
	return moved(resize.MemoryBytes, m.resize.MemoryBytes) || moved(resize.CPUMillis, m.resize.CPUMillis) ||
		moved(resize.MemoryLimitBytes, m.resize.MemoryLimitBytes) || moved(resize.CPULimitMillis, m.resize.CPULimitMillis)
}

func hostCPUMillis(observation orchestrator.WorkerObservation) int64 {
	if declared := observation.Declared; declared != nil && declared.Host.CPUMillis > 0 {
		return declared.Host.CPUMillis
	}
	if usage := observation.Usage; usage != nil && usage.Host != nil && usage.Host.CPUs > 0 {
		return usage.Host.CPUs * 1000
	}
	return 0
}
