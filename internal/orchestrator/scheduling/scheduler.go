package scheduling

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

var ErrNoCandidate = errors.New("no compatible Worker candidate")

const ReasonInsufficientResources = "insufficient resources"

type Request struct {
	RequiredCapabilities []string
	Resources            workload.Resources
	MaxObservationAge    time.Duration
	ExcludedWorkerIDs    []string

	PreferredRegions []string

	Reservation string
}

type Rejection struct {
	WorkerID string
	Reason   string
}

type Placement struct {
	WorkerID string
	NodeID   string
	Score    int64
	Rejected []Rejection
}

type Scheduler struct {
	registry *registry.Registry

	mu sync.Mutex

	pending map[string][]reservation
	freed   map[string][]reservation
}

type reservation struct {
	key       string
	resources workload.Resources
	at        time.Time
}

const reservationSettle = 2 * time.Second

const maxReservationAge = time.Minute

func New(registry *registry.Registry) *Scheduler {
	return &Scheduler{registry: registry, pending: make(map[string][]reservation), freed: make(map[string][]reservation)}
}

func (s *Scheduler) Select(request Request, now time.Time) (Placement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectCountingPending(request, now)
}

func (s *Scheduler) selectCountingPending(request Request, now time.Time) (Placement, error) {
	placement, err := s.selectLocked(request, now, true)
	if errors.Is(err, ErrNoCandidate) {
		return s.selectLocked(request, now, false)
	}
	return placement, err
}

func (s *Scheduler) Reserve(key string, request Request, now time.Time) (Placement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetLocked(key, now)
	placement, err := s.selectCountingPending(request, now)
	if err == nil {
		s.pending[placement.WorkerID] = append(s.pending[placement.WorkerID],
			reservation{key: key, resources: request.Resources, at: now})
	}
	return placement, err
}

func (s *Scheduler) Hold(workerID, key string, resources workload.Resources, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetLocked(key, now)
	s.pending[workerID] = append(s.pending[workerID], reservation{key: key, resources: resources, at: now})
}

func (s *Scheduler) Release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetLocked(key, time.Time{})
}

func (s *Scheduler) Free(workerID, key string, resources workload.Resources, receivedAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	observation, observed := s.registry.Observation(workerID)
	counted := observed && !observation.ObservedAt.After(receivedAt) && !slices.ContainsFunc(s.pending[workerID], func(current reservation) bool {
		return current.key == key && !observation.ObservedAt.After(current.at.Add(reservationSettle))
	})
	s.forgetLocked(key, receivedAt)
	if counted {
		s.freed[workerID] = append(s.freed[workerID], reservation{key: key, resources: resources, at: receivedAt})
	}
}

func (s *Scheduler) forgetLocked(key string, now time.Time) {
	for _, entries := range []map[string][]reservation{s.pending, s.freed} {
		for workerID, reservations := range entries {
			reservations = slices.DeleteFunc(reservations, func(current reservation) bool {
				return current.key == key || (!now.IsZero() && now.Sub(current.at) > maxReservationAge)
			})
			if len(reservations) == 0 {
				delete(entries, workerID)
			} else {
				entries[workerID] = reservations
			}
		}
	}
}

func (s *Scheduler) Fits(workerID string, request Request, extra workload.Resources, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.MaxObservationAge <= 0 {
		request.MaxObservationAge = 30 * time.Second
	}
	observation, ok := s.registry.Observation(workerID)
	if !ok {
		return false
	}
	observation.Available = s.availableLocked(observation, now, true).SubFloor(extra)
	return rejectionReason(observation, s.registry.Reservation(workerID), request, now) == ""
}

func (s *Scheduler) availableLocked(observation orchestratordomain.WorkerObservation, now time.Time, countPending bool) workload.Resources {
	available := observation.Available.Add(s.unreportedLocked(s.freed, observation, now, 0))
	if countPending {
		available = available.SubFloor(s.unreportedLocked(s.pending, observation, now, reservationSettle))
	}
	return capAt(available, observation.Total)
}

func (s *Scheduler) unreportedLocked(entries map[string][]reservation, observation orchestratordomain.WorkerObservation, now time.Time,
	settle time.Duration) workload.Resources {
	reservations := slices.DeleteFunc(entries[observation.WorkerID], func(current reservation) bool {
		return observation.ObservedAt.After(current.at.Add(settle)) || now.Sub(current.at) > maxReservationAge
	})
	if len(reservations) == 0 {
		delete(entries, observation.WorkerID)
		return workload.Resources{}
	}
	entries[observation.WorkerID] = reservations
	var total workload.Resources
	for _, current := range reservations {
		total = total.Add(current.resources)
	}
	return total
}

func capAt(available, total workload.Resources) workload.Resources {
	limit := func(value, bound int64) int64 {
		if bound > 0 && value > bound {
			return bound
		}
		return value
	}
	available.CPUMillis = limit(available.CPUMillis, total.CPUMillis)
	available.MemoryBytes = limit(available.MemoryBytes, total.MemoryBytes)
	available.ScratchBytes = limit(available.ScratchBytes, total.ScratchBytes)
	available.BandwidthMbps = limit(available.BandwidthMbps, total.BandwidthMbps)
	available.Connections = limit(available.Connections, total.Connections)
	available.Streams = limit(available.Streams, total.Streams)
	available.GPUCount = limit(available.GPUCount, total.GPUCount)
	return available
}

func (s *Scheduler) selectLocked(request Request, now time.Time, countPending bool) (Placement, error) {
	if request.MaxObservationAge <= 0 {
		request.MaxObservationAge = 30 * time.Second
	}
	type candidate struct {
		observation orchestratordomain.WorkerObservation
		near        int
		score       int64
	}
	var candidates []candidate
	placement := Placement{}
	for _, observation := range s.registry.Observations() {
		observation.Available = s.availableLocked(observation, now, countPending)
		reason := rejectionReason(observation, s.registry.Reservation(observation.WorkerID), request, now)
		if reason != "" {
			placement.Rejected = append(placement.Rejected, Rejection{WorkerID: observation.WorkerID, Reason: reason})
			continue
		}
		score := observation.Available.BandwidthMbps*1_000_000 + observation.Available.MemoryBytes/(1<<20)
		near := 0
		if broad := BroadRegion(observation); broad != "" {
			for _, region := range request.PreferredRegions {
				if region == broad {
					near++
				}
			}
		}
		candidates = append(candidates, candidate{observation: observation, near: near, score: score})
	}
	if len(candidates) == 0 {
		return placement, ErrNoCandidate
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].near != candidates[j].near {
			return candidates[i].near > candidates[j].near
		}
		if candidates[i].score == candidates[j].score {
			return candidates[i].observation.WorkerID < candidates[j].observation.WorkerID
		}
		return candidates[i].score > candidates[j].score
	})
	selected := candidates[0]
	placement.WorkerID = selected.observation.WorkerID
	placement.NodeID = selected.observation.NodeID
	placement.Score = selected.score
	return placement, nil
}

func BroadRegion(observation orchestratordomain.WorkerObservation) string {
	if observation.Media != nil && observation.Media.RegionClaim != nil &&
		slices.Contains(mediacontracts.BroadRegions, *observation.Media.RegionClaim) {
		return *observation.Media.RegionClaim
	}
	if slices.Contains(mediacontracts.BroadRegions, observation.Region) {
		return observation.Region
	}
	return ""
}

func rejectionReason(observation orchestratordomain.WorkerObservation, reservation string, request Request, now time.Time) string {
	if slices.Contains(request.ExcludedWorkerIDs, observation.WorkerID) {
		return "excluded by placement request"
	}
	if reservation != "" && reservation != request.Reservation {
		return "reserved for " + reservation
	}
	if observation.Status != "active" {
		return "not active"
	}
	if observation.ObservedAt.IsZero() || now.Sub(observation.ObservedAt) > request.MaxObservationAge {
		return "stale observation"
	}
	for _, capability := range request.RequiredCapabilities {
		if !slices.Contains(observation.Capabilities, capability) {
			return fmt.Sprintf("missing capability %s", capability)
		}
	}
	if !observation.Available.Fits(request.Resources) {
		return ReasonInsufficientResources
	}
	return ""
}
