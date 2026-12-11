package packager

import (
	"sync"
	"time"
)

const programDateMaxLag = 30 * time.Second

type programClock struct {
	mu    sync.Mutex
	set   bool
	media float64
	wall  time.Time
}

func (c *programClock) date(start, duration float64, arrived time.Time, jumped bool) time.Time {
	live := arrived.Add(-time.Duration(duration * float64(time.Second)))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.set && !jumped {
		date := c.wall.Add(time.Duration((start - c.media) * float64(time.Second)))
		if !date.After(live) && live.Sub(date) <= programDateMaxLag {
			return date
		}
	}
	c.set, c.media, c.wall = true, start, live
	return live
}
