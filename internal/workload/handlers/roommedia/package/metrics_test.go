package packager

import (
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestSegmentPublishTime(t *testing.T) {
	timings := &publishTimings{}
	var load mc.NodeLoad
	timings.fill(time.Now(), &load)
	if load.SegmentPublishMS != nil {
		t.Fatalf("segment_publish_ms %d before any segment", *load.SegmentPublishMS)
	}
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	rend.timings = timings
	if err := rend.setInit(testInit(t)); err != nil {
		t.Fatal(err)
	}
	sequence := 0
	feed := func(from, to float64, late time.Duration) {
		t.Helper()
		for _, fragment := range videoRun(t, &sequence, from, to) {
			if err := rend.addFragmentAt(fragment, time.Now().Add(-late)); err != nil {
				t.Fatal(err)
			}
		}
	}
	measured := func(what string) int64 {
		t.Helper()
		var load mc.NodeLoad
		timings.fill(time.Now(), &load)
		if load.SegmentPublishMS == nil {
			t.Fatalf("%s: no segment_publish_ms", what)
		}
		if err := contracts.ValidateMediaNodeLoad(load); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return *load.SegmentPublishMS
	}

	feed(0, 10, 200*time.Millisecond)

	feed(10, 10.5, 5*time.Second)
	if got := measured("five segments"); got < 200 || got > 1_000 {
		t.Fatalf("segment_publish_ms %d, want about 200", got)
	}

	rend.reconnected()
	feed(11, 11.5, 0)
	if got := measured("after a reconnect gap"); got > 1_000 {
		t.Fatalf("segment_publish_ms %d: the segment a reconnect completed counted", got)
	}

	feed(12, 12.5, 5*time.Second)
	rend.finish()
	if got := measured("after the stop"); got > 1_000 {
		t.Fatalf("segment_publish_ms %d: the segment the stop completed counted", got)
	}

	feed(14, 16, 3*time.Second)
	feed(16, 16.5, 0)
	if got := measured("a slow segment"); got < 3_000 || got > 4_000 {
		t.Fatalf("segment_publish_ms %d, want about 3000 (the slowest of six)", got)
	}
}
