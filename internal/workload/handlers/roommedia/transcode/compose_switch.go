package transcode

import (
	"log"
	"math"
	"strconv"
)

const (
	keyWaitMS     = 1000
	layoutDwellMS = 5000
)

type layoutSwitch struct {
	layout layout
	at     int64
}

func (s *layoutSwitch) Error() string { return "the program's layout changed" }

type pendingSwitch struct {
	layout layout
	since  int64
	at     int64
}

func (c *composer) plan(run *programRun, horizon, now int64) (int64, *layoutSwitch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if run == nil && len(c.tracks) == 0 {
		return horizon, nil
	}
	target := c.targetLayout(now)
	if run != nil && (target.equal(run.layout) || now-run.start < layoutDwellMS && !c.leaves(run.layout, now)) {
		c.pending = nil
		return horizon, nil
	}
	if c.pending == nil || !c.pending.layout.equal(target) {
		c.pending = &pendingSwitch{layout: target, since: now}
		log.Printf("media transcode %s: program layout %s", c.nodeID(), target.describe())
	}
	pending := c.pending
	held := horizon
	if run != nil {
		held = min(horizon, pending.since)
	}
	if pending.at == 0 {
		at, complete := int64(math.MaxInt64), true
		for _, id := range target.videos() {
			feed := c.feeds[id]
			if feed != nil && feed.opensBy(pending.since) {
				continue
			}
			key, ok := int64(0), false
			if feed != nil {
				key, ok = feed.keyAfter(pending.since)
			}
			if !ok {
				complete = false
				continue
			}
			at = min(at, key)
		}
		if !complete && now-pending.since < keyWaitMS {
			return held, nil
		}
		if at == math.MaxInt64 {
			at = pending.since + 1
		}
		pending.at = at
	}
	if horizon < pending.at-1 {
		return horizon, nil
	}
	c.pending = nil
	return pending.at - 1, &layoutSwitch{layout: target, at: pending.at}
}

func (c *composer) leaves(run layout, now int64) bool {
	for _, id := range run.videos() {
		track, ok := c.tracks[id]
		feed := c.feeds[id]
		if !ok || !showable(track) || feed == nil || !feed.ready(now) {
			return true
		}
	}
	return false
}

func (l layout) describe() string {
	out := ""
	if l.screen != "" {
		out = "screen " + l.screen + ", "
	}
	out += strconv.Itoa(len(l.tiles)) + " tiles ("
	for i, tile := range l.tiles {
		if i > 0 {
			out += ", "
		}
		out += tile.participant
		if tile.camera != "" {
			out += " camera " + tile.camera
		}
	}
	return out + ")"
}
