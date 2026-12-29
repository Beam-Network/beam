package broadcast

import (
	"math"
	"slices"
	"sync"
	"time"
)

const MetricsWindow = 10 * time.Second

const maxWindowSamples = 1024

type SampleWindow struct {
	mu      sync.Mutex
	samples []windowSample
}

type windowSample struct {
	at    time.Time
	value int64
}

func (w *SampleWindow) Add(at time.Time, value int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prune(at)
	if len(w.samples) >= maxWindowSamples {
		w.samples = append(w.samples[:0], w.samples[1:]...)
	}
	w.samples = append(w.samples, windowSample{at: at, value: value})
}

func (w *SampleWindow) Max(now time.Time) (int64, bool) {
	values := w.values(now)
	if len(values) == 0 {
		return 0, false
	}
	return slices.Max(values), true
}

func (w *SampleWindow) Percentile(now time.Time, p float64) (int64, bool) {
	values := w.values(now)
	if len(values) == 0 {
		return 0, false
	}
	slices.Sort(values)
	rank := int(math.Ceil(p * float64(len(values))))
	return values[min(max(rank, 1), len(values))-1], true
}

func (w *SampleWindow) values(now time.Time) []int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prune(now)
	values := make([]int64, 0, len(w.samples))
	for _, sample := range w.samples {
		values = append(values, sample.value)
	}
	return values
}

func (w *SampleWindow) prune(now time.Time) {
	cut := 0
	for cut < len(w.samples) && now.Sub(w.samples[cut].at) > MetricsWindow {
		cut++
	}
	if cut > 0 {
		w.samples = append(w.samples[:0], w.samples[cut:]...)
	}
}

func RoundMS(d time.Duration) int64 { return max(d.Round(time.Millisecond).Milliseconds(), 0) }
