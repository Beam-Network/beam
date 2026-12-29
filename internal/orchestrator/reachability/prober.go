package reachability

import (
	"context"
	"crypto/ed25519"
	"log"
	"regexp"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestrator "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

const (
	DefaultPeriod = 3 * time.Minute

	DefaultRetry = 30 * time.Second

	scanInterval = 5 * time.Second

	maxObservationAge = time.Minute

	maxConcurrentProbes = 16
)

type ProbeFunc func(ctx context.Context, endpoint, nodeID string) error

var endpointPattern = regexp.MustCompile(`^[\x21-\x7e]+:[0-9]{1,5}$`)

func probeable(observation orchestrator.WorkerObservation) bool {
	return len(observation.CircuitEndpoint) <= 255 && endpointPattern.MatchString(observation.CircuitEndpoint) &&
		len(observation.NodePublicKey) == ed25519.PublicKeySize && circuit.NodeID(observation.NodePublicKey) == observation.NodeID
}

func publicProbe(ctx context.Context, endpoint, nodeID string) error {
	return circuit.ProbeEndpoint(ctx, endpoint, nodeID, circuit.RefuseLocalAddress)
}

type Prober struct {
	observations func() []orchestrator.WorkerObservation
	probe        ProbeFunc
	period       time.Duration
	retry        time.Duration
	now          func() time.Time

	mu      sync.Mutex
	records map[string]record

	inflight map[string]bool

	slots chan struct{}

	running sync.WaitGroup
}

type record struct {
	nodeID    string
	endpoint  string
	reachable bool
	checkedAt time.Time
}

func NewProber(observations func() []orchestrator.WorkerObservation, probe ProbeFunc, period, retry time.Duration) *Prober {
	if probe == nil {
		probe = publicProbe
	}
	if period <= 0 {
		period = DefaultPeriod
	}
	if retry <= 0 {
		retry = DefaultRetry
	}
	return &Prober{observations: observations, probe: probe, period: period, retry: retry, now: time.Now,
		records: map[string]record{}, inflight: map[string]bool{}, slots: make(chan struct{}, maxConcurrentProbes)}
}

func (p *Prober) Class(observation orchestrator.WorkerObservation) string {
	if !probeable(observation) {
		return actionrun.ReachabilityRelayOnly
	}
	p.mu.Lock()
	last, ok := p.records[observation.WorkerID]
	p.mu.Unlock()
	if ok && last.reachable && last.nodeID == observation.NodeID && last.endpoint == observation.CircuitEndpoint &&
		p.now().Sub(last.checkedAt) <= 2*p.period {
		return actionrun.ReachabilityDirect
	}
	return actionrun.ReachabilityRelayOnly
}

func (p *Prober) Run(ctx context.Context) {
	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()
	defer p.Wait()
	for {
		p.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Prober) Sweep(ctx context.Context) {
	now := p.now()
	due := []orchestrator.WorkerObservation{}
	live := map[string]bool{}
	p.mu.Lock()
	for _, observation := range p.observations() {
		if !probeable(observation) || now.Sub(observation.ObservedAt) > maxObservationAge {
			continue
		}
		live[observation.WorkerID] = true
		if p.inflight[observation.WorkerID] {
			continue
		}
		last, ok := p.records[observation.WorkerID]
		wait := p.retry
		if last.reachable {
			wait = p.period
		}
		if !ok || last.nodeID != observation.NodeID || last.endpoint != observation.CircuitEndpoint || now.Sub(last.checkedAt) >= wait {
			due = append(due, observation)
		}
	}
	for workerID := range p.records {
		if !live[workerID] {
			delete(p.records, workerID)
		}
	}
	for _, observation := range due {
		p.inflight[observation.WorkerID] = true
	}
	p.mu.Unlock()

	for _, observation := range due {
		p.running.Add(1)
		go func() {
			defer p.running.Done()
			defer func() {
				p.mu.Lock()
				delete(p.inflight, observation.WorkerID)
				p.mu.Unlock()
			}()
			select {
			case p.slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-p.slots }()
			p.check(ctx, observation)
		}()
	}
}

func (p *Prober) Wait() { p.running.Wait() }

func (p *Prober) check(ctx context.Context, observation orchestrator.WorkerObservation) {
	err := p.probe(ctx, observation.CircuitEndpoint, observation.NodeID)
	if ctx.Err() != nil {
		return
	}
	next := record{nodeID: observation.NodeID, endpoint: observation.CircuitEndpoint, reachable: err == nil, checkedAt: p.now()}
	p.mu.Lock()
	last, known := p.records[observation.WorkerID]
	p.records[observation.WorkerID] = next
	p.mu.Unlock()
	changed := !known || last.reachable != next.reachable || last.endpoint != next.endpoint || last.nodeID != next.nodeID
	switch {
	case err != nil && changed:
		log.Printf("Worker %s is relay_only: its circuit endpoint %q failed the dial-back probe: %v",
			observation.WorkerID, observation.CircuitEndpoint, err)
	case err == nil && changed:
		log.Printf("Worker %s is direct: its circuit endpoint %q passed the dial-back probe", observation.WorkerID, observation.CircuitEndpoint)
	}
}
