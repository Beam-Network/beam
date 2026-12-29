package edge

import (
	"sync/atomic"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type cacheLookups struct {
	hits, misses atomic.Int64
}

func (c *cacheLookups) lookup(hit bool) {
	if hit {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
}

func (c *cacheLookups) fill(_ time.Time, load *mc.NodeLoad) {
	hits, misses := c.hits.Load(), c.misses.Load()
	load.CacheHits, load.CacheMisses = &hits, &misses
}
