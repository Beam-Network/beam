package seat

import (
	"maps"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const seatLiveProgressInterval = runcontrol.ProgressMinIntervalSeconds*time.Second + 500*time.Millisecond

type liveProgress struct {
	latest     *runseat.LiveProgress
	released   *runseat.LiveProgress
	releasedAt time.Time
	changed    bool
	seq        int64
}

func (s *seatHost) noteProgress(invocation string, report computehost.ProgressReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running != invocation {
		return
	}
	if s.live.latest == nil || s.live.latest.InvocationID != invocation {
		s.live.latest = &runseat.LiveProgress{InvocationID: invocation}
	}
	latest := s.live.latest
	if report.Steps != nil {
		latest.Steps = report.Steps
	}
	if report.Epochs != nil {
		latest.Epochs = report.Epochs
	}
	if report.Metrics != nil {
		latest.Metrics = report.Metrics
	}
	if report.Sample != nil {
		latest.Sample = report.Sample
	}
	s.live.changed = true
}

func (s *seatHost) clearProgressLocked() {
	s.live.latest, s.live.released, s.live.changed = nil, nil, false
}

func (s *seatHost) releaseLiveLocked() bool {
	if !s.live.changed || s.live.latest == nil || time.Since(s.live.releasedAt) < seatLiveProgressInterval {
		return false
	}
	s.live.seq++
	released := *s.live.latest
	released.Seq = s.live.seq
	if released.Steps != nil {
		steps := *released.Steps
		released.Steps = &steps
	}
	if released.Epochs != nil {
		epochs := *released.Epochs
		released.Epochs = &epochs
	}
	released.Metrics = maps.Clone(released.Metrics)
	if released.Sample != nil {
		sample := *released.Sample
		released.Sample = &sample
	}
	s.live.released, s.live.releasedAt, s.live.changed = &released, time.Now(), false
	return true
}
