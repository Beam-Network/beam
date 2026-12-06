package record

import (
	"sync"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type selector struct {
	mu      sync.Mutex
	layers  map[uint8]*layerState
	current int
	restart bool
	gap     bool
}

type layerState struct {
	binding *binding
	bound   time.Time
	last    time.Time
	framed  bool
	asked   time.Time
}

func newSelector() *selector {
	return &selector{layers: map[uint8]*layerState{}, current: -1, restart: true}
}

func (s *selector) bind(value *binding, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.layers[value.spatial] = &layerState{binding: value, bound: now}
}

func (s *selector) unbind(value *binding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if layer := s.layers[value.spatial]; layer != nil && layer.binding == value {
		delete(s.layers, value.spatial)
		if s.current == int(value.spatial) {
			s.current, s.gap = -1, true
		}
	}
}

func (l *layerState) sending(now time.Time) bool {
	if l.framed {
		return now.Sub(l.last) < layerSilence
	}
	return now.Sub(l.bound) < layerSilence
}

func (s *selector) target(now time.Time) int {
	best := -1
	for spatial, layer := range s.layers {
		if int(spatial) > best && layer.sending(now) {
			best = int(spatial)
		}
	}
	return best
}

type decision struct {
	write   bool
	flags   uint8
	restart bool
	ask     *binding
}

func (s *selector) frame(value *binding, key, dropped bool, now time.Time) decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	layer := s.layers[value.spatial]
	if layer == nil || layer.binding != value {
		return decision{}
	}
	layer.last, layer.framed = now, true
	var result decision
	spatial := int(value.spatial)
	if dropped && spatial == s.current {
		s.gap = true
		result.ask = s.askLocked(layer, now)
	}
	target := s.target(now)
	switch {
	case spatial == s.current:
	case spatial == target && key:
		if s.current >= 0 {
			s.gap = true
		}
		s.current = spatial
	default:
		if spatial == target {
			result.ask = s.askLocked(layer, now)
		}
		return result
	}
	result.write = true
	if key {
		result.flags |= mc.SFrameChunkFlagKeyFrame
	}
	if s.gap {
		result.flags |= mc.SFrameChunkFlagDiscontinuity
	}
	result.restart, s.restart, s.gap = s.restart, false, false
	return result
}

func (s *selector) pending(now time.Time) *binding {
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.target(now)
	if target < 0 || target == s.current {
		return nil
	}
	return s.askLocked(s.layers[uint8(target)], now)
}

func (s *selector) askLocked(layer *layerState, now time.Time) *binding {
	if layer == nil || now.Sub(layer.asked) < pliInterval {
		return nil
	}
	layer.asked = now
	return layer.binding
}
