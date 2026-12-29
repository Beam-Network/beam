package packager

import (
	"bufio"
	"bytes"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	mp4codecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

func cmafFragment(t *testing.T, sequence int, base, duration uint64, key bool) []byte {
	t.Helper()
	part := fmp4.Part{SequenceNumber: uint32(sequence), Tracks: []*fmp4.PartTrack{{ID: 1, BaseTime: base,
		Samples: []*fmp4.Sample{{Duration: uint32(duration), IsNonSyncSample: !key, Payload: bytes.Repeat([]byte{byte(sequence)}, 64)}}}}}
	var buffer seekablebuffer.Buffer
	if err := part.Marshal(&buffer); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func testAudioInit(t *testing.T) []byte {
	t.Helper()
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 48_000, Codec: &mp4codecs.MPEG4Audio{
		Config: mpeg4audio.AudioSpecificConfig{Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 48_000, ChannelConfig: 2}}}}}
	var buffer seekablebuffer.Buffer
	if err := init.Marshal(&buffer); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func videoRun(t *testing.T, sequence *int, from, to float64) [][]byte {
	t.Helper()
	var fragments [][]byte
	for at := from; at < to-1e-9; at += 0.5 {
		length := min(0.5, to-at)
		*sequence++
		key := int64(at*1000)%2000 == 0
		fragments = append(fragments, cmafFragment(t, *sequence, uint64(at*testTimescale+0.5), uint64(length*testTimescale+0.5), key))
	}
	return fragments
}

func stream(init []byte, runs ...[][]byte) []byte {
	var body bytes.Buffer
	body.Write(init)
	for i, run := range runs {
		if i > 0 {
			body.Write(init)
		}
		for _, fragment := range run {
			body.Write(fragment)
		}
	}
	return body.Bytes()
}

func consume(t *testing.T, rend *rendition, body []byte, parent string) {
	t.Helper()
	err := consumeCMAF(bufio.NewReader(bytes.NewReader(body)), rend, parent, func(int) {}, func(err error) { t.Fatalf("fragment: %v", err) })
	if err != io.EOF {
		t.Fatalf("consume: %v", err)
	}
}

func playlistText(t *testing.T, rend *rendition, skip bool) string {
	t.Helper()
	body, err := rend.playlist(skip, nil)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func segmentAfterDiscontinuities(playlist string) []string {
	var uris []string
	pending := false
	for _, line := range strings.Split(playlist, "\n") {
		switch {
		case line == "#EXT-X-DISCONTINUITY":
			pending = true
		case pending && strings.HasPrefix(line, "seg_") && !strings.Contains(line, "#"):
			uris, pending = append(uris, line), false
		}
	}
	return uris
}

func firstAfterDiscontinuities(playlist string) []string {
	var names []string
	pending := false
	for _, line := range strings.Split(playlist, "\n") {
		switch {
		case line == "#EXT-X-DISCONTINUITY":
			pending = true
		case pending && strings.HasPrefix(line, "#EXT-X-PART:"):
			name := line[strings.Index(line, `URI="`)+5:]
			names, pending = append(names, name[:strings.IndexByte(name, '"')]), false
		case pending && strings.HasPrefix(line, "seg_"):
			names, pending = append(names, line), false
		}
	}
	return names
}

func discontinuityTags(playlist string) int {
	return strings.Count(playlist, "\n#EXT-X-DISCONTINUITY\n")
}

func TestNewEncoderRunStartsADiscontinuity(t *testing.T) {
	rend := newRendition("source", true, 2_000, 500, 7_200, 6, "", nil)
	var recorded []*segment
	rend.onSegment = func(_ *rendition, seg *segment) { recorded = append(recorded, seg) }
	sequence := 0
	first := videoRun(t, &sequence, 0, 11.0+1.0/6)
	second := videoRun(t, &sequence, 12, 24.5)
	consume(t, rend, stream(testInit(t), first, second), "transcode-1")

	text := playlistText(t, rend, false)
	if !strings.Contains(text, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") {
		t.Fatalf("discontinuity sequence:\n%s", text)
	}
	if !strings.Contains(text, "#EXTINF:1.16667,\nseg_5.m4s\n") {
		t.Fatalf("the first run's last segment is not listed with its 1.167 s:\n%s", text)
	}
	if got := segmentAfterDiscontinuities(text); len(got) != 1 || got[0] != "seg_6.m4s" {
		t.Fatalf("EXT-X-DISCONTINUITY precedes %v, want exactly the second run's first segment seg_6.m4s:\n%s", got, text)
	}
	if strings.Count(text, "#EXT-X-MAP:") != 1 {
		t.Fatalf("the same init must stay one EXT-X-MAP (no new init version):\n%s", text)
	}

	for _, seg := range recorded {
		if seg.discontinuity != (seg.msn == 6) {
			t.Fatalf("recorded segment %d discontinuity %v", seg.msn, seg.discontinuity)
		}
	}
}

func TestDiscontinuitySequenceAsTheWindowSlides(t *testing.T) {
	rend := newRendition("source", true, 2_000, 500, 20, 6, "", nil)
	sequence := 0
	first := videoRun(t, &sequence, 0, 11.0+1.0/6)
	second := videoRun(t, &sequence, 12, 20.5)
	consume(t, rend, stream(testInit(t), first, second), "transcode-1")
	text := playlistText(t, rend, false)
	if !strings.Contains(text, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") || len(segmentAfterDiscontinuities(text)) != 1 {
		t.Fatalf("with the boundary in the window:\n%s", text)
	}
	for _, fragment := range videoRun(t, &sequence, 20.5, 60.5) {
		if err := rend.addFragment(fragment); err != nil {
			t.Fatal(err)
		}
	}
	text = playlistText(t, rend, false)
	if !strings.Contains(text, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") || len(segmentAfterDiscontinuities(text)) != 0 {
		t.Fatalf("after the boundary left the window:\n%s", text)
	}

	long := newRendition("source", true, 2_000, 500, 7_200, 3, "", nil)
	sequence = 0
	consume(t, long, stream(testInit(t), videoRun(t, &sequence, 0, 11.0+1.0/6), videoRun(t, &sequence, 12, 42.5)), "transcode-1")
	if full := playlistText(t, long, false); !strings.Contains(full, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") || len(segmentAfterDiscontinuities(full)) != 1 {
		t.Fatalf("full playlist:\n%s", full)
	}
	delta := playlistText(t, long, true)
	if !strings.Contains(delta, "#EXT-X-SKIP:") || !strings.Contains(delta, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") ||
		len(segmentAfterDiscontinuities(delta)) != 0 {
		t.Fatalf("delta playlist skipping the boundary:\n%s", delta)
	}
}

func TestNewTranscodeParentStartsADiscontinuity(t *testing.T) {
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	if rend.otherParent("transcode-1") {
		t.Fatal("the first parent is not a change")
	}
	sequence := 0
	consume(t, rend, stream(testInit(t), videoRun(t, &sequence, 0, 9.5)), "transcode-1")
	if rend.otherParent("transcode-1") {
		t.Fatal("a reconnect to the same parent is not a change")
	}
	consume(t, rend, nil, "transcode-2")
	if !rend.otherParent("transcode-2") {
		t.Fatal("a stream that never delivered its init recorded the new parent")
	}
	consume(t, rend, stream(testInit(t), videoRun(t, &sequence, 10, 16.5)), "transcode-2")
	if got := segmentAfterDiscontinuities(playlistText(t, rend, false)); len(got) != 1 || got[0] != "seg_5.m4s" {
		t.Fatalf("EXT-X-DISCONTINUITY precedes %v, want seg_5.m4s", got)
	}
	if rend.otherParent("transcode-2") {
		t.Fatal("the new parent is not recorded after its init")
	}
}

func TestOpenSegmentOfANewRunCarriesItsDiscontinuity(t *testing.T) {
	rend := newRendition("source", true, 2_000, 500, 7_200, 6, "", nil)
	sequence := 0
	consume(t, rend, stream(testInit(t), videoRun(t, &sequence, 0, 11.0+1.0/6), videoRun(t, &sequence, 12, 12.5)), "transcode-1")
	text := playlistText(t, rend, false)
	if got := firstAfterDiscontinuities(text); len(got) != 1 || got[0] != "seg_6.0.m4s" {
		t.Fatalf("EXT-X-DISCONTINUITY precedes %v, want the open segment's first part seg_6.0.m4s:\n%s", got, text)
	}
	if !strings.Contains(text, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") || strings.Count(text, "#EXT-X-MAP:") != 1 {
		t.Fatalf("open segment of the new run:\n%s", text)
	}
	for _, fragment := range videoRun(t, &sequence, 12.5, 14.5) {
		if err := rend.addFragment(fragment); err != nil {
			t.Fatal(err)
		}
	}
	text = playlistText(t, rend, false)
	if got := firstAfterDiscontinuities(text); len(got) != 1 || got[0] != "seg_6.0.m4s" || discontinuityTags(text) != 1 {
		t.Fatalf("once complete, the tag stays on seg_6 only (%v):\n%s", got, text)
	}
	if got := segmentAfterDiscontinuities(text); len(got) != 1 || got[0] != "seg_6.m4s" || !strings.Contains(text, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") {
		t.Fatalf("completed segment of the new run (%v):\n%s", got, text)
	}
}

func TestPullReconnectDropsTheReplayAndMarksAForwardGap(t *testing.T) {
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	sequence := 0
	consume(t, rend, stream(testInit(t), videoRun(t, &sequence, 0, 11.5)), "transcode-1")
	replay := videoRun(t, &sequence, 10, 11.5)
	consume(t, rend, stream(testInit(t), append(replay, videoRun(t, &sequence, 12, 16.5)...)), "transcode-1")
	text := playlistText(t, rend, false)
	if got := segmentAfterDiscontinuities(text); len(got) != 1 || got[0] != "seg_6.m4s" {
		t.Fatalf("a 0.5 s gap across the reconnect: EXT-X-DISCONTINUITY precedes %v, want seg_6.m4s:\n%s", got, text)
	}
	rend.mu.Lock()
	defer rend.mu.Unlock()
	for _, seg := range rend.segments {
		if seg.msn == 5 && (len(seg.parts) != 3 || math.Abs(seg.duration-1.5) > 1e-6) {
			t.Fatalf("segment 5 holds %d parts, %.3f s: the replay was placed again", len(seg.parts), seg.duration)
		}
	}

	continued := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	sequence = 0
	consume(t, continued, stream(testInit(t), videoRun(t, &sequence, 0, 11.5)), "transcode-1")
	consume(t, continued, stream(testInit(t), videoRun(t, &sequence, 10, 16.5)), "transcode-1")
	if got := segmentAfterDiscontinuities(playlistText(t, continued, false)); len(got) != 0 {
		t.Fatalf("a reconnect without loss marked %v", got)
	}
}

func TestSourceLadderAudioRepeatsTheRunDiscontinuity(t *testing.T) {
	starts := &segmentStarts{}
	video := newRendition("source", true, 2_000, 500, 7_200, 6, "", nil)
	video.source, video.starts = true, starts
	audio := newRendition("audio", false, 2_000, 500, 7_200, 6, "", nil)
	audio.source, audio.follow = true, starts
	if err := video.setInit(testInit(t)); err != nil {
		t.Fatal(err)
	}
	audioInit := testAudioInit(t)
	if err := audio.setInit(audioInit); err != nil {
		t.Fatal(err)
	}
	sequence, audioSequence := 0, 0
	audioRun := func(from, to float64) {
		for at := from; at < to-1e-9; at += 0.5 {
			audioSequence++
			if err := audio.addFragment(cmafFragment(t, audioSequence, uint64(at*48_000+0.5), 24_000, true)); err != nil {
				t.Fatal(err)
			}
		}
	}
	interleave := func(from, to float64) {
		for _, fragment := range videoRun(t, &sequence, from, to) {
			if err := video.addFragment(fragment); err != nil {
				t.Fatal(err)
			}
		}
	}
	interleave(0, 11.0+1.0/6)
	audioRun(0, 11)
	if err := video.newRun(testInit(t)); err != nil {
		t.Fatal(err)
	}
	if err := audio.newRun(audioInit); err != nil {
		t.Fatal(err)
	}

	interleave(12, 12.5)
	audioRun(12, 12.5)
	for _, rend := range []*rendition{video, audio} {
		text := playlistText(t, rend, false)
		if got := firstAfterDiscontinuities(text); len(got) != 1 || got[0] != "seg_6.0.m4s" || !strings.Contains(text, "#EXT-X-DISCONTINUITY-SEQUENCE:0\n") {
			t.Fatalf("%s: open segment of the new run (%v):\n%s", rend.id, got, text)
		}
	}
	interleave(12.5, 14)
	audioRun(12.5, 14)
	for at := 14.0; at < 24; at += 2 {
		interleave(at, at+2)
		audioRun(at, at+2)
	}
	videoText, audioText := playlistText(t, video, false), playlistText(t, audio, false)
	if len(segmentAfterDiscontinuities(videoText)) != 1 || len(segmentAfterDiscontinuities(audioText)) != 1 {
		t.Fatalf("one discontinuity per rendition:\n%s\n%s", videoText, audioText)
	}
	for _, rend := range []*rendition{video, audio} {
		rend.mu.Lock()
		for _, seg := range rend.segments {
			if seg.discontinuity != (seg.timeIndex == 6) {
				t.Errorf("%s segment %d (time index %d) discontinuity %v", rend.id, seg.msn, seg.timeIndex, seg.discontinuity)
			}
		}
		rend.mu.Unlock()
	}
}
