package broadcast

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func longPlaylist() []byte {
	var body strings.Builder
	body.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXT-X-MAP:URI=\"init_0123456789abcdef.mp4\"\n")
	for index := range 7200 {
		fmt.Fprintf(&body, "#EXTINF:2.00000,\nseg_%d.m4s\n", 1_000_000+index)
	}
	body.WriteString("#EXT-X-PART:DURATION=0.5,URI=\"seg_1007200.0.m4s\"\n#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"seg_1007200.1.m4s\"\n")
	return []byte(body.String())
}

func TestTaggedPlaylistsAreTheReference(t *testing.T) {
	cache := newTagCache()
	for _, body := range [][]byte{longPlaylist(), []byte("#EXTM3U\n"), {}, []byte("#EXTM3U\nseg_1.m4s?x=0000000000000000\r\n#EXT-X-MAP:URI=\"a\"\n"),
		[]byte("seg_1.m4s?v=1111111111111111\nseg_0000000000000000.m4s")} {
		for _, tag := range []string{"AAAAAAAAAAAAAAAA", "0123456789abcdef", "0000000000000000", "1111111111111111"} {
			for range 2 {
				if got, want := string(cache.tag(body, tag)), mc.TagMediaPlaylist(string(body), tag); got != want {
					t.Fatalf("%.80q with %s:\n%.200s\n%.200s", body, tag, got, want)
				}
			}
		}
		if got := cache.tag(body, "short"); string(got) != string(body) {
			t.Fatal("an invalid tag")
		}
	}

	first := cache.tag(longPlaylist(), "AAAAAAAAAAAAAAAA")
	_ = cache.tag(longPlaylist(), "BBBBBBBBBBBBBBBB")
	if strings.Contains(string(first), "BBBB") {
		t.Fatal("a shared buffer")
	}
	for index := range 200 {
		cache.tag(append(longPlaylist(), fmt.Sprintf("seg_%d.m4s\n", index)...), "AAAAAAAAAAAAAAAA")
	}
	if cache.size > tagCacheBytes || cache.order.Len() != len(cache.byKey) {
		t.Fatalf("%d bytes, %d and %d entries", cache.size, cache.order.Len(), len(cache.byKey))
	}

	body := longPlaylist()
	cache.tag(body, "AAAAAAAAAAAAAAAA")
	if allocations := testing.AllocsPerRun(50, func() { cache.tag(body, "CCCCCCCCCCCCCCCC") }); allocations > 2 {
		t.Fatalf("%.0f allocations", allocations)
	}
}

func BenchmarkTagLongPlaylist(b *testing.B) {
	cache, body := newTagCache(), longPlaylist()
	b.ReportAllocs()
	for b.Loop() {
		cache.tag(body, "AAAAAAAAAAAAAAAA")
	}
}

func BenchmarkTagLongPlaylistReference(b *testing.B) {
	body := longPlaylist()
	b.ReportAllocs()
	for b.Loop() {
		mc.TagMediaPlaylist(string(body), "AAAAAAAAAAAAAAAA")
	}
}

func TestTagLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, tagLogFile)
	now := time.Now().UnixMilli()
	line := func(nonce string, at int64) string {
		encoded, _ := json.Marshal(tagEntry{Nonce: nonce, Identity: "user-" + nonce, SeenMS: at})
		return string(encoded) + "\n"
	}
	content := line("second", now-1000) + "not json\n" + strings.Repeat("x", 100_000) + "\n" + line("first", now-5000) + line("second", now-2000) +
		line("old", now-tagTTL.Milliseconds()) + line("ahead", now+3_600_000) + strings.TrimSuffix(line("last", now), "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	log := openTagLog(dir)
	entries := log.load(now)
	var nonces []string
	for _, entry := range entries {
		nonces = append(nonces, fmt.Sprintf("%s:%d", entry.Nonce, now-entry.SeenMS))
	}
	if got := fmt.Sprint(nonces); got != "[first:5000 second:1000 ahead:0 last:0]" && got != "[first:5000 second:1000 last:0 ahead:0]" {
		t.Fatal(got)
	}
	if again, lines := readTags(path, now); len(again) != 4 || lines != 5 {
		t.Fatalf("%d entries in %d lines after the rewrite", len(again), lines)
	}

	log.compactAt = 50
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		log.run(ctx, func() int64 { return now })
		close(done)
	}()
	for index := range 500 {
		log.append(tagEntry{Nonce: fmt.Sprintf("n%d", index%10), Identity: "user", SeenMS: now})
	}
	cancel()
	<-done
	if again, lines := readTags(path, now); len(again) != 14 || lines > 80 || log.lost.Load() != 0 {
		t.Fatalf("%d entries in %d lines, %d lost", len(again), lines, log.lost.Load())
	}

	stuck := openTagLog(dir)
	started := time.Now()
	for index := range 3 * tagQueue {
		stuck.append(tagEntry{Nonce: fmt.Sprint(index), SeenMS: now})
	}
	if stuck.lost.Load() != 2*tagQueue || time.Since(started) > time.Second {
		t.Fatal(stuck.lost.Load(), time.Since(started))
	}
}
