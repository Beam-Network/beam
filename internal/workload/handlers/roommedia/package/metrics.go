package packager

import (
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

type publishTimings struct {
	window broadcast.SampleWindow
}

func (p *publishTimings) published(seg *segment, now time.Time) {
	if p == nil || seg.lastArrived.IsZero() {
		return
	}
	p.window.Add(now, broadcast.RoundMS(now.Sub(seg.lastArrived)))
}

func (p *publishTimings) fill(now time.Time, load *mc.NodeLoad) {
	if value, ok := p.window.Percentile(now, 0.95); ok {
		load.SegmentPublishMS = &value
	}
}
