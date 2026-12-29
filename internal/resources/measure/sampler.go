package measure

import (
	"context"
	"log"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/workload/domain"
)

const ServeAgentLabel = "beam.serve.agent"

const (
	defaultSampleInterval = 10 * time.Second
	engineTimeout         = 10 * time.Second

	oomRetention     = 2 * time.Minute
	errorLogInterval = 10 * time.Minute
)

type Workload struct {
	WorkloadID string
	AttemptID  string

	ServeAgent string
	Ended      bool
}

type SamplerConfig struct {
	Engine      string
	ScratchRoot string

	GPUs     bool
	Interval time.Duration

	Workloads func() []Workload
	Logf      func(string, ...any)
}

type attemptKey struct{ workloadID, attemptID string }

type container struct {
	id     string
	key    attemptKey
	cgroup string
	alive  bool

	sample    cgroupSample
	sampledAt time.Time
	cpuMillis int64

	oomEvents int64
	goneAt    time.Time
}

func (c *container) ooms() int64 { return max(c.sample.oomKills, c.oomEvents) }

func (c *container) limitOOMs() int64 { return c.sample.limitOOMs }

func (c *container) unreadOOMs() int64 {
	if c.sampledAt.IsZero() {
		return c.oomEvents
	}
	return 0
}

type attempt struct {
	peak int64

	oomBase    int64
	limitBase  int64
	unreadBase int64
	lastSeen   time.Time
}

type Sampler struct {
	config SamplerConfig
	latest atomic.Pointer[domain.Usage]

	mu         sync.Mutex
	containers map[string]*container
	ignored    map[string]struct{}
	attempts   map[attemptKey]*attempt
	lastCPU    cpuTimes
	hasCPU     bool
	lastSample time.Time
	lastLog    map[string]time.Time
}

func NewSampler(config SamplerConfig) *Sampler {
	if !Supported() {
		return nil
	}
	if config.Interval <= 0 {
		config.Interval = defaultSampleInterval
	}
	if config.Logf == nil {
		config.Logf = log.Printf
	}
	return &Sampler{config: config, containers: map[string]*container{}, ignored: map[string]struct{}{},
		attempts: map[attemptKey]*attempt{}, lastLog: map[string]time.Time{}}
}

func (s *Sampler) Usage() *domain.Usage {
	if s == nil {
		return nil
	}
	usage := s.latest.Load()
	if usage == nil || time.Since(usage.SampledAt) > 3*s.config.Interval {
		return nil
	}
	return usage
}

func (s *Sampler) Run(ctx context.Context) {
	if s == nil {
		return
	}
	if s.config.Engine != "" {
		go s.watchOOM(ctx)
	}
	ticker := time.NewTicker(s.config.Interval)
	defer ticker.Stop()
	for {
		s.sample(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Sampler) sample(ctx context.Context) {

	var workloads []Workload
	if s.config.Workloads != nil {
		workloads = s.config.Workloads()
	}
	index := indexWorkloads(workloads)
	var listed map[string]bool
	var inspected []inspectedContainer
	if s.config.Engine != "" {
		listed = s.listContainers(ctx)
		if unresolved := s.unresolved(listed); len(unresolved) > 0 {
			inspected = s.inspect(ctx, unresolved, index)
		}
	}
	var vram map[int]int64
	var gpus []domain.GPUUsage
	if s.config.GPUs {
		gpus = queryGPUUsage(ctx)
		vram = queryProcessVRAM(ctx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	usage := &domain.Usage{SampledAt: now.UTC()}
	if !s.lastSample.IsZero() {
		usage.WindowMillis = now.Sub(s.lastSample).Milliseconds()
	}
	s.lastSample = now
	usage.Host = s.sampleHost()
	if usage.Host != nil {
		usage.Host.GPUs = gpus
	}
	if s.config.Engine != "" {
		s.trackContainers(inspected, listed, now)
	}
	usage.Workloads = s.workloadUsage(workloads, vram, now)
	s.latest.Store(usage)
}

func (s *Sampler) sampleHost() *domain.HostUsage {
	memory, err := readMeminfo()
	if err != nil || memory.total <= 0 {
		s.logOnce("meminfo", "usage: read /proc/meminfo: %v", err)
		return nil
	}
	host := &domain.HostUsage{MemoryTotalBytes: memory.total, MemoryAvailableBytes: memory.available,
		MemoryUsedBytes: max(0, memory.total-memory.available)}
	if times, cpus, err := readCPUStat(); err == nil {
		host.CPUs = cpus
		if s.hasCPU && times.total > s.lastCPU.total && times.busy >= s.lastCPU.busy {
			share := float64(times.busy-s.lastCPU.busy) / float64(times.total-s.lastCPU.total)
			host.CPUMillis = int64(share * float64(cpus*1000))
		}
		s.lastCPU, s.hasCPU = times, true
	}
	host.OOMKills, _ = readOOMKills()
	host.Pressure = readPressure()
	if s.config.ScratchRoot != "" {
		if free, _, err := filesystemSpace(s.config.ScratchRoot); err == nil {
			host.ScratchFreeBytes = free
		}
	}
	return host
}

type workloadIndex struct {
	byAttempt map[string]attemptKey
	byServe   map[string]attemptKey
	active    map[attemptKey]bool
}

func indexWorkloads(workloads []Workload) workloadIndex {
	index := workloadIndex{byAttempt: map[string]attemptKey{}, byServe: map[string]attemptKey{}, active: map[attemptKey]bool{}}
	for _, workload := range workloads {
		key := attemptKey{workload.WorkloadID, workload.AttemptID}
		index.byAttempt[workload.WorkloadID+"\x00"+workload.AttemptID] = key
		if workload.ServeAgent != "" {
			index.byServe[workload.ServeAgent] = key
		}
		if !workload.Ended {
			index.active[key] = true
		}
	}
	return index
}

func (index workloadIndex) resolve(labels map[string]string) (attemptKey, bool) {
	if workloadID, attemptID := labels[domain.ContainerWorkloadLabel], labels[domain.ContainerAttemptLabel]; workloadID != "" && attemptID != "" {
		key, ok := index.byAttempt[workloadID+"\x00"+attemptID]
		return key, ok
	}
	if agent := labels[ServeAgentLabel]; agent != "" {
		key, ok := index.byServe[agent]
		return key, ok
	}
	return attemptKey{}, false
}

func (s *Sampler) listContainers(ctx context.Context) map[string]bool {
	listed := map[string]bool{}
	for _, label := range []string{domain.ContainerAttemptLabel, ServeAgentLabel} {
		output, err := s.engine(ctx, "ps", "-q", "--no-trunc", "--filter", "label="+label)
		if err != nil {
			s.mu.Lock()
			s.logOnce("ps", "usage: list containers: %v", err)
			s.mu.Unlock()
			return nil
		}
		for _, id := range strings.Fields(output) {
			listed[id] = true
		}
	}
	return listed
}

func (s *Sampler) unresolved(listed map[string]bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var unresolved []string
	for id := range listed {
		if _, skip := s.ignored[id]; skip {
			continue
		}
		if tracked, ok := s.containers[id]; !ok || tracked.cgroup == "" {
			unresolved = append(unresolved, id)
		}
	}
	if listed != nil {
		for id := range s.ignored {
			if !listed[id] {
				delete(s.ignored, id)
			}
		}
	}
	return unresolved
}

func (s *Sampler) trackContainers(inspected []inspectedContainer, listed map[string]bool, now time.Time) {
	for _, found := range inspected {
		if !found.resolved {

			s.ignored[found.id] = struct{}{}
			continue
		}
		if found.cgroupErr != nil {
			s.logOnce("cgroup", "usage: container %s: %v", shortID(found.id), found.cgroupErr)
			continue
		}
		if found.cgroup == "" {
			continue
		}
		tracked := s.containers[found.id]
		if tracked == nil {
			tracked = &container{id: found.id, key: found.key}
			s.containers[found.id] = tracked
		}
		tracked.cgroup, tracked.alive = found.cgroup, true
		s.attemptOf(found.key).lastSeen = now
	}

	for _, tracked := range s.containers {
		if !tracked.alive {
			continue
		}
		if listed != nil && !listed[tracked.id] {
			tracked.alive, tracked.goneAt = false, now
			continue
		}
		reading, err := readCgroup(tracked.cgroup)
		if err != nil {
			tracked.alive, tracked.goneAt = false, now
			continue
		}
		tracked.cpuMillis = 0
		if !tracked.sampledAt.IsZero() && reading.cpuUsage >= tracked.sample.cpuUsage {
			if elapsed := now.Sub(tracked.sampledAt).Microseconds(); elapsed > 0 {
				tracked.cpuMillis = (reading.cpuUsage - tracked.sample.cpuUsage) * 1000 / elapsed
			}
		}
		tracked.sample, tracked.sampledAt = reading, now
	}
}

const inspectFormat = `{{.Id}}	{{.State.Pid}}	{{index .Config.Labels "` + domain.ContainerWorkloadLabel + `"}}	{{index .Config.Labels "` +
	domain.ContainerAttemptLabel + `"}}	{{index .Config.Labels "` + ServeAgentLabel + `"}}`

type inspectedContainer struct {
	id        string
	key       attemptKey
	resolved  bool
	cgroup    string
	cgroupErr error
}

func (s *Sampler) inspect(ctx context.Context, ids []string, index workloadIndex) []inspectedContainer {

	output, err := s.engine(ctx, append([]string{"inspect", "--format", inspectFormat}, ids...)...)
	if err != nil && output == "" {
		s.mu.Lock()
		s.logOnce("inspect", "usage: inspect containers: %v", err)
		s.mu.Unlock()
		return nil
	}
	var found []inspectedContainer
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			continue
		}
		entry := inspectedContainer{id: strings.TrimSpace(fields[0])}
		entry.key, entry.resolved = index.resolve(map[string]string{
			domain.ContainerWorkloadLabel: labelValue(fields[2]),
			domain.ContainerAttemptLabel:  labelValue(fields[3]),
			ServeAgentLabel:               labelValue(fields[4]),
		})
		if pid, err := strconv.Atoi(strings.TrimSpace(fields[1])); entry.resolved && err == nil && pid > 0 {
			entry.cgroup, entry.cgroupErr = processCgroup(pid)
		}
		found = append(found, entry)
	}
	return found
}

func labelValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "<no value>" {
		return ""
	}
	return value
}

func (s *Sampler) attemptOf(key attemptKey) *attempt {
	state := s.attempts[key]
	if state == nil {
		state = &attempt{}
		s.attempts[key] = state
	}
	return state
}

func (s *Sampler) workloadUsage(workloads []Workload, vram map[int]int64, now time.Time) []domain.WorkloadUsage {
	index := indexWorkloads(workloads)
	vramByContainer := s.attributeVRAM(vram)
	entries := map[attemptKey]*domain.WorkloadUsage{}
	peaks := map[attemptKey]int64{}
	unlimited := map[attemptKey]bool{}
	limits, unread := map[attemptKey]int64{}, map[attemptKey]int64{}
	for id, tracked := range s.containers {
		state := s.attemptOf(tracked.key)
		entry := entries[tracked.key]
		if entry == nil {
			entry = &domain.WorkloadUsage{WorkloadID: tracked.key.workloadID, AttemptID: tracked.key.attemptID}
			entries[tracked.key] = entry
		}
		entry.OOMKills += tracked.ooms()
		limits[tracked.key] += tracked.limitOOMs()
		unread[tracked.key] += tracked.unreadOOMs()
		if !tracked.alive {
			continue
		}
		state.lastSeen = now
		reading := tracked.sample
		entry.Containers++
		entry.MemoryBytes += reading.workingSet()
		entry.MemoryCurrentBytes += reading.memoryCurrent
		peaks[tracked.key] += max(reading.memoryPeak, reading.memoryCurrent)
		if reading.memoryLimit == 0 {
			unlimited[tracked.key] = true
		}
		entry.MemoryLimitBytes += reading.memoryLimit
		entry.CPUMillis += tracked.cpuMillis
		entry.CPUUsageMicros += reading.cpuUsage
		entry.CPUThrottledMicros += reading.cpuThrottled
		entry.CPUThrottledPeriods += reading.cpuThrottledPeriods
		entry.VRAMBytes += vramByContainer[id]
	}
	for key, state := range s.attempts {
		if entries[key] == nil {
			entries[key] = &domain.WorkloadUsage{WorkloadID: key.workloadID, AttemptID: key.attemptID}
		}
		entry := entries[key]
		entry.OOMKills += state.oomBase
		limitOOMs := limits[key] + state.limitBase
		entry.LimitOOMs = &limitOOMs
		entry.UnreadOOMKills = unread[key] + state.unreadBase
		state.peak = max(state.peak, peaks[key])
		entry.MemoryPeakBytes = state.peak
		if unlimited[key] {
			entry.MemoryLimitBytes = 0
		}
	}

	var report []domain.WorkloadUsage
	for key, entry := range entries {
		state := s.attempts[key]
		recent := now.Sub(state.lastSeen) <= oomRetention
		switch {
		case entry.Containers > 0:
		case entry.OOMKills > 0 && (index.active[key] || recent):
			entry.Ended = true
		default:
			if !index.active[key] && !recent {
				s.forget(key)
			}
			continue
		}
		report = append(report, *entry)
	}

	for id, tracked := range s.containers {
		if !tracked.alive && now.Sub(tracked.goneAt) > oomRetention {
			s.attemptOf(tracked.key).oomBase += tracked.ooms()
			s.attemptOf(tracked.key).limitBase += tracked.limitOOMs()
			s.attemptOf(tracked.key).unreadBase += tracked.unreadOOMs()
			delete(s.containers, id)
		}
	}
	sort.Slice(report, func(left, right int) bool {
		if report[left].WorkloadID != report[right].WorkloadID {
			return report[left].WorkloadID < report[right].WorkloadID
		}
		return report[left].AttemptID < report[right].AttemptID
	})
	if len(report) > domain.MaxUsageWorkloads {
		report = report[:domain.MaxUsageWorkloads]
	}
	return report
}

func (s *Sampler) forget(key attemptKey) {
	delete(s.attempts, key)
	for id, tracked := range s.containers {
		if tracked.key == key {
			delete(s.containers, id)
		}
	}
}

func (s *Sampler) attributeVRAM(byProcess map[int]int64) map[string]int64 {
	if len(byProcess) == 0 {
		return nil
	}
	byContainer := map[string]int64{}
	for pid, bytes := range byProcess {
		cgroup, err := processCgroup(pid)
		if err != nil {
			continue
		}
		for id, tracked := range s.containers {
			if tracked.alive && (cgroup == tracked.cgroup || strings.HasPrefix(cgroup, tracked.cgroup+"/")) {
				byContainer[id] += bytes
				break
			}
		}
	}
	return byContainer
}

func (s *Sampler) engine(ctx context.Context, arguments ...string) (string, error) {
	commandContext, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	output, err := exec.CommandContext(commandContext, s.config.Engine, arguments...).Output()
	return string(output), err
}

func (s *Sampler) logOnce(kind, format string, args ...any) {
	now := time.Now()
	if last, ok := s.lastLog[kind]; ok && now.Sub(last) < errorLogInterval {
		return
	}
	s.lastLog[kind] = now
	s.config.Logf(format, args...)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
