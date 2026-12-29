package transcode

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

const fpsWindowSeconds = int64(broadcast.MetricsWindow / time.Second)

const encoderRunGap = 5 * time.Second

type encoderMetrics struct {
	errors atomic.Int64

	mu sync.Mutex

	frames map[string]*secondCounts

	running int
	ended   time.Time
	since   time.Time
}

func newEncoderMetrics(ladder *mc.TranscodeLadder) *encoderMetrics {
	metrics := &encoderMetrics{frames: map[string]*secondCounts{}}
	if mc.IsSourceLadder(ladder) {
		return metrics
	}
	for _, rendition := range ladder.Video {
		metrics.frames[rendition.RenditionID] = &secondCounts{}
	}
	return metrics
}

func (m *encoderMetrics) runStarted(now time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running == 0 && now.Sub(m.ended) > encoderRunGap {
		m.since = time.Time{}
	}
	m.running++
}

func (m *encoderMetrics) runEnded(now time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running--; m.running <= 0 {
		m.running, m.ended = 0, now
	}
}

func (m *encoderMetrics) frame(renditionID string, now time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := m.frames[renditionID]
	if counts == nil {
		return
	}
	if m.since.IsZero() {
		m.since = now
	}
	counts.add(now.Unix())
}

func (m *encoderMetrics) exited(ctx context.Context, err error) {
	if m != nil && err != nil && ctx.Err() == nil {
		m.errors.Add(1)
	}
}

func (m *encoderMetrics) failed() {
	if m != nil {
		m.errors.Add(1)
	}
}

func (m *encoderMetrics) fps(now time.Time) *float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := now.Unix()
	start := end - fpsWindowSeconds
	if len(m.frames) == 0 || m.running == 0 || m.since.IsZero() || m.since.After(time.Unix(start, 0)) {
		return nil
	}
	slowest := int64(-1)
	for _, counts := range m.frames {
		if frames := counts.sum(start, end); slowest < 0 || frames < slowest {
			slowest = frames
		}
	}
	value := math.Round(float64(slowest)/float64(fpsWindowSeconds)*100) / 100
	return &value
}

func (m *encoderMetrics) fill(now time.Time, load *mc.NodeLoad) {
	errors := m.errors.Load()
	load.EncoderErrors, load.EncoderFPS = &errors, m.fps(now)
}

type secondCounts struct {
	seconds [fpsWindowSeconds + 1]int64
	counts  [fpsWindowSeconds + 1]int64
}

func (c *secondCounts) add(second int64) {
	slot := second % int64(len(c.counts))
	if c.seconds[slot] != second {
		c.seconds[slot], c.counts[slot] = second, 0
	}
	c.counts[slot]++
}

func (c *secondCounts) sum(from, to int64) int64 {
	var total int64
	for slot, second := range c.seconds {
		if second >= from && second < to {
			total += c.counts[slot]
		}
	}
	return total
}
