package ingest

import (
	"sync"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

const keyframeJumpTicks = 10 * 90000

type keyframeIntervals struct {
	mu sync.Mutex

	track     int
	haveTrack bool

	last, lastKey int64
	haveKey       bool

	closed broadcast.SampleWindow
}

func (k *keyframeIntervals) observe(track int, dts int64, key bool, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.haveTrack {
		k.track, k.haveTrack = track, true
	}
	if track != k.track {
		return
	}
	jumped := k.haveKey && (dts < k.last || dts-k.last > keyframeJumpTicks)
	if jumped {
		k.closed.Add(now, k.last-k.lastKey)
		k.lastKey = dts
	}
	k.last = dts
	if !key {
		return
	}
	if k.haveKey && !jumped {
		k.closed.Add(now, dts-k.lastKey)
	}
	k.lastKey, k.haveKey = dts, true
}

func (k *keyframeIntervals) longestMS(now time.Time) *int64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.haveKey {
		return nil
	}
	longest := k.last - k.lastKey
	if closed, ok := k.closed.Max(now); ok {
		longest = max(longest, closed)
	}
	value := (max(longest, 0) + 45) / 90
	return &value
}

func (r *Role) metrics(now time.Time, load *mc.NodeLoad) {
	publisher := r.hub.Current()
	if publisher == nil {
		return
	}
	r.mu.Lock()
	state := r.publishers[publisher]
	r.mu.Unlock()
	if state != nil {
		load.KeyframeIntervalMS = state.keyframes.longestMS(now)
	}
}
