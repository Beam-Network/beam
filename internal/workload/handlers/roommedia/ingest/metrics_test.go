package ingest

import (
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func gop(k *keyframeIntervals, track int, dts int64, at time.Time, seconds float64) (int64, time.Time) {
	frames := int(seconds * 30)
	for frame := 0; frame < frames; frame++ {
		k.observe(track, dts, frame == 0, at)
		dts += 3000
		at = at.Add(time.Second / 30)
	}
	return dts, at
}

func TestKeyframeIntervalIsTheLongestOverTheWindow(t *testing.T) {
	var k keyframeIntervals
	start := time.Unix(1_800_000_000, 0)
	k.observe(0, 0, false, start)
	if value := k.longestMS(start); value != nil {
		t.Fatalf("keyframe_interval_ms %d before the first key frame", *value)
	}
	dts, at := gop(&k, 0, 90000, start, 2)
	dts, at = gop(&k, 0, dts, at, 2)
	if value := k.longestMS(at); value == nil || *value != 2000 {
		t.Fatalf("2 s GOPs: %v, want 2000", value)
	}

	dts, at = gop(&k, 0, dts, at, 4)
	dts, at = gop(&k, 0, dts, at, 2)
	closedAt := at.Add(-2 * time.Second)
	if value := k.longestMS(at); value == nil || *value != 4000 {
		t.Fatalf("after a 4 s GOP: %v, want 4000", value)
	}
	for at.Before(closedAt.Add(11 * time.Second)) {
		dts, at = gop(&k, 0, dts, at, 2)
	}
	if value := k.longestMS(at); value == nil || *value != 2000 {
		t.Fatalf("the 4 s GOP left the window: %v, want 2000", value)
	}

	var burst keyframeIntervals
	burst.observe(0, 0, true, start)
	burst.observe(0, 180000, true, start.Add(time.Millisecond))
	if value := burst.longestMS(start); value == nil || *value != 2000 {
		t.Fatalf("a burst: %v, want 2000", value)
	}

	dts, at = gop(&k, 0, dts, at, 1)
	for frame := 0; frame < 6*30; frame++ {
		k.observe(0, dts, false, at)
		dts += 3000
		at = at.Add(time.Second / 30)
	}
	if value := k.longestMS(at); value == nil || *value != 6967 {
		t.Fatalf("no key frame for 7 s: %v, want 6967 (DTS of the last frame)", value)
	}

	k.observe(1, dts+900000, true, at)
	k.observe(0, dts+50*90000, false, at)
	if value := k.longestMS(at); value == nil || *value != 6967 {
		t.Fatalf("after a jump: %v, want 6967 (the interval the jump ended)", value)
	}
	jumpedAt := at
	dts, at = dts+50*90000+3000, at.Add(time.Second/30)
	for at.Before(jumpedAt.Add(11 * time.Second)) {
		dts, at = gop(&k, 0, dts, at, 2)
	}
	if value := k.longestMS(at); value == nil || *value != 2000 {
		t.Fatalf("the jump left the window: %v, want 2000", value)
	}
	var load mc.NodeLoad
	load.KeyframeIntervalMS = k.longestMS(at)
	if err := contracts.ValidateMediaNodeLoad(load); err != nil {
		t.Fatal(err)
	}
}

func TestIngestReportsTheCurrentPublishersKeyframes(t *testing.T) {
	role := &Role{hub: NewHub(0), publishers: map[*Publisher]*publisherState{}}
	video := []TrackInfo{{Video: true, Codec: CodecH264}}
	now := time.Now()
	report := func() *int64 {
		var load mc.NodeLoad
		role.metrics(now, &load)
		return load.KeyframeIntervalMS
	}
	if value := report(); value != nil {
		t.Fatalf("keyframe_interval_ms %d without a publisher", *value)
	}
	attach := func() *publisherState {
		publisher, state := &Publisher{Protocol: ProtocolRTMP}, &publisherState{tracks: video}
		role.publishers[publisher] = state
		role.hub.Attach(publisher, video, nil)
		return state
	}
	first := attach()
	first.saw(Unit{Track: 0, DTS: 0, Key: true}, video[0])
	first.saw(Unit{Track: 0, DTS: 3 * 90000, Key: true}, video[0])
	if value := report(); value == nil || *value != 3000 {
		t.Fatalf("first publisher: %v, want 3000", value)
	}
	second := attach()
	if value := report(); value != nil {
		t.Fatalf("a new publisher before its first key frame: %d", *value)
	}
	second.saw(Unit{Track: 0, DTS: 0, Key: true}, video[0])
	second.saw(Unit{Track: 0, DTS: 90000, Key: false}, video[0])
	if value := report(); value == nil || *value != 1000 {
		t.Fatalf("second publisher: %v, want 1000 (its open interval)", value)
	}
}
