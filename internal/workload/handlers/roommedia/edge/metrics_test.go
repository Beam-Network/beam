package edge

import (
	"net/http"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestCacheLookupsCountHitsAndMisses(t *testing.T) {
	f := newHLSFixture(t)
	served := 0
	get := func(path string, want int) {
		t.Helper()
		if status, body := f.get(path); status != want {
			t.Fatalf("%s: %d %s", path, status, body)
		}
		served++
	}
	if status, _ := f.get("master.m3u8"); status == http.StatusOK {
		t.Fatal("a multivariant request without a token was served")
	}
	for _, nonce := range []string{"nonce-player-0001", "nonce-player-0002"} {
		playlistPath := f.join(nonce, "")
		served++
		_, playlist := f.get(playlistPath)
		served++
		for _, uri := range objects(playlist) {
			get("1080p/"+uri, http.StatusOK)
		}
		get("1080p/missing.m4s", http.StatusNotFound)
	}
	hits, misses := f.role.lookups.hits.Load(), f.role.lookups.misses.Load()
	if hits+misses != int64(served) {
		t.Fatalf("%d hits and %d misses for %d served requests", hits, misses, served)
	}
	if upstream := len(f.upstream()); misses != int64(upstream) {
		t.Fatalf("%d misses, %d upstream requests: each miss here goes upstream", misses, upstream)
	}

	if hits < 4 || misses < 6 {
		t.Fatalf("%d hits and %d misses", hits, misses)
	}
	var load mc.NodeLoad
	f.role.lookups.fill(time.Now(), &load)
	if load.CacheHits == nil || *load.CacheHits != hits || load.CacheMisses == nil || *load.CacheMisses != misses {
		t.Fatalf("load cache_hits %v cache_misses %v", load.CacheHits, load.CacheMisses)
	}
	if err := contracts.ValidateMediaNodeLoad(load); err != nil {
		t.Fatal(err)
	}
}
