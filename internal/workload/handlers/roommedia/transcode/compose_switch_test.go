package transcode

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

type stage struct {
	t        *testing.T
	c        *composer
	audio    *audioSlot
	now      int64
	keyEvery int64
	sending  map[string]bool
	deaf     map[string]bool
	answered map[stageLayer]int64
	lastKey  map[stageLayer]int64
	runs     []*stageRun

	since []int64
}

type stageLayer struct {
	slot  *videoSlot
	track string
}

type stageRun struct {
	run    *programRun
	begun  int64
	blocks []mediaBlock
}

func newStage(t *testing.T) *stage {
	c, audio := testComposer(t)
	return &stage{t: t, c: c, audio: audio, keyEvery: 3000, sending: map[string]bool{}, deaf: map[string]bool{},
		answered: map[stageLayer]int64{}, lastKey: map[stageLayer]int64{}}
}

func (s *stage) until(end int64, at func(now int64)) {
	for ; s.now <= end; s.now += opusFrameMS {
		now := s.now
		if at != nil {
			at(now)
		}
		s.audio.push(uint32(48*now), now, opusPacket(now))
		if now%40 == 0 {
			s.c.mu.Lock()
			slots := slices.Clone(s.c.video)
			s.c.mu.Unlock()
			for _, slot := range slots {
				if slot.trackID == "" || !s.sending[slot.trackID] {
					continue
				}
				layer := stageLayer{slot, slot.trackID}
				last, seen := s.lastKey[layer]
				key := !seen || now-last >= s.keyEvery
				if answered, ok := s.answered[layer]; slot.asked && (!ok || answered != slot.keyAsked) && !s.deaf[slot.trackID] {
					key, s.answered[layer] = true, slot.keyAsked
				}
				if key {
					s.lastKey[layer] = now
				}
				s.c.onVideoFrame(slot, videoFrame{at: now, key: key, codec: "vp8", data: videoData(slot.spatial, now)}, now)
			}
		}
		hadPending := s.c.pending != nil
		if len(s.runs) == 0 {
			if _, next := s.c.plan(nil, now-playoutDelayMS, now); next != nil {
				s.start(*next)
			}
		} else {
			current := s.runs[len(s.runs)-1]
			blocks, next := current.run.flush(now-playoutDelayMS, now)
			current.blocks = append(current.blocks, blocks...)
			if !hadPending && (s.c.pending != nil || next != nil) {
				s.since = append(s.since, now)
			}
			if next != nil {
				s.start(*next)
			}
		}
		s.c.maintainVideo(now, s.current())
	}
}

func (s *stage) start(next layoutSwitch) {
	s.runs = append(s.runs, &stageRun{run: s.c.program(next), begun: s.now})
}

func (s *stage) current() *programRun {
	if len(s.runs) == 0 {
		return nil
	}
	return s.runs[len(s.runs)-1].run
}

func (r *stageRun) feedTrack(id string) uint64 {
	for _, shown := range r.run.feeds {
		if shown.feed.trackID == id {
			return shown.track
		}
	}
	return 0
}

func (s *stage) check() {
	t := s.t
	t.Helper()
	lastAudio := int64(-1)
	end := int64(-1 << 62)
	for i, current := range s.runs {
		start := current.run.start
		started := map[uint64]bool{}
		previous := map[uint64]int64{}
		for _, block := range current.blocks {
			if block.at <= end {
				t.Fatalf("run %d writes a block at %d, not after the previous run's end at %d", i, block.at, end)
			}
			switch {
			case block.track == pictureTrack:
				if block.at != start {
					t.Fatalf("run %d's picture at %d, want at its start %d", i, block.at, start)
				}
			case block.track >= audioTrackBase:
				if lastAudio >= 0 && block.at != lastAudio+opusFrameMS {
					t.Fatalf("run %d's audio at %d follows %d: want no gap and no overlap", i, block.at, lastAudio)
				}
				lastAudio = block.at
				if number, ok := packetNumber(block.data); !ok || 2*(number-block.at) >= opusFrameMS || 2*(block.at-number) > opusFrameMS {
					t.Fatalf("run %d's audio at %d carries %v, want the packet captured then", i, block.at, block.data)
				}
			default:
				capture := videoCapture(block.data)
				if !started[block.track] && (!block.key || block.at < start) {
					t.Fatalf("run %d's video track %d starts at %d (key %v), want a key frame from %d", i, block.track, block.at, block.key, start)
				}
				if carried := block.at == start && capture < start; !carried && capture != block.at {
					t.Fatalf("run %d's video at %d carries the frame captured at %d", i, block.at, capture)
				}
				if last, ok := previous[block.track]; ok && !block.key && capture != last+40 {
					t.Fatalf("run %d's video track %d has the frame captured at %d after %d", i, block.track, capture, last)
				}
				started[block.track], previous[block.track] = true, capture
			}
		}
		for _, block := range current.blocks {
			end = max(end, block.at)
		}
	}
}

func (r *stageRun) lastFrame(id string) int64 {
	track, last := r.feedTrack(id), int64(-1)
	for _, block := range r.blocks {
		if track != 0 && block.track == track {
			last = block.at
		}
	}
	return last
}

func (r *stageRun) carried(id string) []int64 {
	track := r.feedTrack(id)
	var out []int64
	for _, block := range r.blocks {
		if track != 0 && block.track == track && block.at == r.run.start && videoCapture(block.data) < r.run.start {
			out = append(out, videoCapture(block.data))
		}
	}
	return out
}

func (r *stageRun) firstFrame(id string) int64 {
	track := r.feedTrack(id)
	for _, block := range r.blocks {
		if track != 0 && block.track == track && videoCapture(block.data) == block.at {
			return block.at
		}
	}
	return -1
}

func gop(key, last int64) []int64 {
	var out []int64
	for capture := key; capture <= last; capture += 40 {
		out = append(out, capture)
	}
	return out
}

func TestLayoutChangesStartTheVideosWithTheirOpenGOPs(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	join(t, s.c, "p2", "Grace", 2)
	cam1, cam2 := camera("cam1", "p1"), camera("cam2", "p2")
	publish(t, s.c, cam1)
	publish(t, s.c, microphone("mic2", "p2"))
	s.sending["cam1"] = true
	s.until(8600, func(now int64) {
		switch now {
		case 5600:
			publish(t, s.c, cam2)
			s.sending["cam2"] = true
		case 7600:
			mute(t, s.c, cam1, true)
			s.sending["cam1"] = false
		}
	})
	s.check()
	if len(s.runs) != 3 || len(s.since) != 2 {
		t.Fatalf("%d runs after %d layout changes, want three runs after two", len(s.runs), len(s.since))
	}
	first, second, third := s.runs[0], s.runs[1], s.runs[2]
	if first.run.start != 1 || !slices.Equal(first.carried("cam1"), []int64{0}) {
		t.Fatalf("the first run starts at %d with cam1's %v, want at 1 with its key frame at 0", first.run.start, first.carried("cam1"))
	}
	if s.since[0] != 5600 || second.run.start != s.since[0]+1 || s.since[1] != 7600 || third.run.start != s.since[1]+1 {
		t.Fatalf("runs start at %d and %d after the changes seen at %v, want right after 5600 and 7600",
			second.run.start, third.run.start, s.since)
	}

	if got := second.carried("cam1"); !slices.Equal(got, gop(3000, 5600)) || second.firstFrame("cam1") != 5640 {
		t.Fatalf("the second run starts cam1 with %v, then %d, want its open GOP from 3000 to 5600, then its frame at 5640",
			got, second.firstFrame("cam1"))
	}
	if got := second.carried("cam2"); !slices.Equal(got, []int64{5600}) {
		t.Fatalf("the second run starts the camera turned on with %v, want its first key frame at 5600", got)
	}
	if last := first.lastFrame("cam1"); last != 5600 {
		t.Fatalf("the first run's camera ends at %d, want its last frame at 5600", last)
	}
	if third.feedTrack("cam1") != 0 || third.run.layout.tiles[0].camera != "" || third.feedTrack("cam2") == 0 {
		t.Fatalf("after the camera turned off the program shows %s", third.run.layout.describe())
	}
	if got := third.carried("cam2"); !slices.Equal(got, gop(5600, 7600)) {
		t.Fatalf("the third run starts cam2 with %v, want its open GOP from 5600 to 7600", got)
	}
	if last := second.lastFrame("cam1"); last != 7560 {
		t.Fatalf("the camera turned off at 7600 ends at %d, want its last frame at 7560", last)
	}
}

func TestAScreenStaysOnScreenAcrossLayoutChanges(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	join(t, s.c, "p2", "Grace", 2)
	cam2 := camera("cam2", "p2")
	publish(t, s.c, mc.Track{TrackID: "screen1", ParticipantID: "p1", Kind: "video", Source: "screen", Codec: "vp8"})
	publish(t, s.c, cam2)
	s.sending["screen1"], s.sending["cam2"] = true, true
	s.until(12000, func(now int64) {
		switch now {
		case 2000, 10000:
			mute(t, s.c, cam2, true)
			s.sending["cam2"] = false
		case 8000:
			mute(t, s.c, cam2, false)
			s.sending["cam2"] = true
		}
	})
	s.check()
	if len(s.runs) != 4 {
		t.Fatalf("%d runs, want four", len(s.runs))
	}
	for i, current := range s.runs {
		got := current.carried("screen1")
		if len(got) == 0 || current.run.start-got[len(got)-1] > 40 {
			t.Fatalf("run %d starts the screen with %v, want its open GOP up to its start at %d", i, got, current.run.start)
		}
	}
}

func TestLayoutChangeWaitsForAVideoWithoutItsGOPAtMostKeyWait(t *testing.T) {
	s := newStage(t)
	s.keyEvery = 15000
	join(t, s.c, "p1", "Ada", 1)
	join(t, s.c, "p2", "Grace", 2)
	publish(t, s.c, microphone("mic1", "p1"))
	publish(t, s.c, camera("cam2", "p2"))
	s.sending["cam2"], s.deaf["cam2"] = true, true
	s.until(16000, func(now int64) {
		if now == 13000 {
			publish(t, s.c, camera("cam1", "p1"))
			s.sending["cam1"] = true
		}
	})
	s.check()
	if len(s.runs) != 2 {
		t.Fatalf("%d runs, want two", len(s.runs))
	}
	second := s.runs[1]
	if second.run.start != s.since[0]+1 || second.begun < s.since[0]+keyWaitMS {
		t.Fatalf("the second run starts at %d, programmed at %d: want right after the change at %d, once keyWaitMS passed",
			second.run.start, second.begun, s.since[0])
	}
	if got := second.carried("cam1"); !slices.Equal(got, []int64{13000}) {
		t.Fatalf("the second run starts cam1 with %v, want its key frame at 13000", got)
	}
	if got, first := second.carried("cam2"), second.firstFrame("cam2"); got != nil || first != 15000 {
		t.Fatalf("the deaf camera starts with %v, then %d, want its next key frame at 15000", got, first)
	}
}

func TestLayoutWithoutVideosStartsAfterTheChange(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	cam := camera("cam", "p1")
	publish(t, s.c, cam)
	s.sending["cam"] = true
	s.until(3000, func(now int64) {
		if now == 2000 {
			mute(t, s.c, cam, true)
			s.sending["cam"] = false
		}
	})
	s.check()
	if len(s.runs) != 2 || s.runs[1].run.start != s.since[0]+1 || len(s.runs[1].run.feeds) != 0 {
		t.Fatalf("runs %d, want a second run without video from %d", len(s.runs), s.since[0]+1)
	}
	if last := s.runs[0].lastFrame("cam"); last != 1960 {
		t.Fatalf("the camera turned off at 2000 ends at %d, want 1960", last)
	}
}

func TestALayoutChangeWaitsForTheDwell(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	join(t, s.c, "p2", "Grace", 2)
	publish(t, s.c, camera("cam1", "p1"))
	publish(t, s.c, microphone("mic2", "p2"))
	s.sending["cam1"] = true
	s.until(7000, func(now int64) {
		if now == 2000 {
			publish(t, s.c, camera("cam2", "p2"))
			s.sending["cam2"] = true
		}
	})
	s.check()
	if len(s.runs) != 2 || len(s.since) != 1 {
		t.Fatalf("%d runs after %d layout changes, want two runs after one", len(s.runs), len(s.since))
	}
	first, second := s.runs[0], s.runs[1]
	if dwellEnd := first.run.start + layoutDwellMS; s.since[0] < dwellEnd || s.since[0] >= dwellEnd+opusFrameMS {
		t.Fatalf("the camera turned on at 2000 is seen at %d, want at the dwell's end at %d", s.since[0], dwellEnd)
	}
	if second.run.start != s.since[0]+1 || second.feedTrack("cam2") == 0 || second.feedTrack("cam1") == 0 {
		t.Fatalf("the second run starts at %d with %s, want both cameras right after %d", second.run.start,
			second.run.layout.describe(), s.since[0])
	}
}

func TestAChangeUndoneWithinTheDwellChangesNothing(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	join(t, s.c, "p2", "Grace", 2)
	cam2 := camera("cam2", "p2")
	publish(t, s.c, camera("cam1", "p1"))
	publish(t, s.c, microphone("mic2", "p2"))
	s.sending["cam1"] = true
	s.until(8000, func(now int64) {
		switch now {
		case 1000:
			publish(t, s.c, cam2)
			s.sending["cam2"] = true
		case 2000:
			mute(t, s.c, cam2, true)
			s.sending["cam2"] = false
		}
	})
	s.check()
	if len(s.runs) != 1 || len(s.since) != 0 {
		t.Fatalf("%d runs after %d layout changes, want the first run only", len(s.runs), len(s.since))
	}
}

func TestAStoppedCameraLeavesWithinTheDwell(t *testing.T) {
	for _, stop := range []string{"muted", "stalled"} {
		t.Run(stop, func(t *testing.T) {
			s := newStage(t)
			join(t, s.c, "p1", "Ada", 1)
			join(t, s.c, "p2", "Grace", 2)
			cam2 := camera("cam2", "p2")
			publish(t, s.c, camera("cam1", "p1"))
			publish(t, s.c, microphone("mic2", "p2"))
			s.sending["cam1"] = true
			stoppedAt := int64(7000)
			s.until(12000, func(now int64) {
				switch now {
				case 6000:
					publish(t, s.c, cam2)
					s.sending["cam2"] = true
				case stoppedAt:
					if stop == "muted" {
						mute(t, s.c, cam2, true)
					}
					s.sending["cam2"] = false
				}
			})
			s.check()
			if len(s.runs) != 3 || len(s.since) != 2 {
				t.Fatalf("%d runs after %d layout changes, want three runs after two", len(s.runs), len(s.since))
			}
			seen := stoppedAt
			if stop == "stalled" {
				seen = stoppedAt - 40 + videoStallMS
			}
			second, third := s.runs[1], s.runs[2]
			if s.since[1]-second.run.start >= layoutDwellMS || s.since[1] < seen || s.since[1] >= seen+opusFrameMS {
				t.Fatalf("the %s camera leaves at %d, %d ms into the run, want at once at %d", stop, s.since[1],
					s.since[1]-second.run.start, seen)
			}
			if third.feedTrack("cam2") != 0 || third.feedTrack("cam1") == 0 {
				t.Fatalf("after the %s camera the program shows %s", stop, third.run.layout.describe())
			}
		})
	}
}

func TestAToggledCameraEndsAtMostTwoRunsPerDwell(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	cam := camera("cam", "p1")
	publish(t, s.c, microphone("mic", "p1"))
	publish(t, s.c, cam)
	mute(t, s.c, cam, true)
	on := false
	s.until(21000, func(now int64) {
		if now >= 1000 && now%500 == 0 {
			on = !on
			mute(t, s.c, cam, !on)
			s.sending["cam"] = on
		}
	})
	s.check()
	if len(s.runs) < 4 {
		t.Fatalf("%d runs, want the camera on and off the program more than once", len(s.runs))
	}
	for i := 2; i < len(s.runs); i++ {
		if gap := s.runs[i].run.start - s.runs[i-2].run.start; gap < layoutDwellMS {
			t.Fatalf("runs %d to %d start within %d ms, want at most two runs per %d ms", i-2, i, gap, layoutDwellMS)
		}
	}
}

func TestFirstRunStartsWithTheFirstPublishedTrack(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Ada", 1)
	s.until(3000, nil)
	if len(s.runs) != 0 {
		t.Fatalf("%d runs before anyone published, want none", len(s.runs))
	}
	published := s.now
	publish(t, s.c, microphone("mic", "p1"))
	s.until(4000, nil)
	s.check()
	if len(s.runs) != 1 {
		t.Fatalf("%d runs, want one", len(s.runs))
	}
	first := s.runs[0].run
	if want := []tile{{participant: "p1", name: "Ada"}}; first.start != published+1 || !slices.Equal(first.layout.tiles, want) {
		t.Fatalf("the first run starts at %d with %v, want %d with %v", first.start, first.layout.tiles, published+1, want)
	}
}

func TestComposeGraphLaysTheVideosOut(t *testing.T) {
	plan := composePlan{width: 1280, height: 720, videos: []composedVideo{
		{place: rect{18, 8, 618, 348}, hidden: 41}, {place: rect{644, 8, 618, 348}}}}
	args := ffmpegArgs(&testLadder, inputPlan{format: "matroska", hasVideo: true, audioInputs: 8, compose: &plan},
		encoderPlan{gpu: []bool{false}})
	if slices.Contains(args, "lavfi") {
		t.Fatal("a composed program has a generated input")
	}
	input := slices.Index(args, "pipe:0")
	if reinit := slices.Index(args, "-reinit_filter"); reinit < 0 || reinit > input || args[reinit+1] != "0" {
		t.Fatal("a composed program's graph is rebuilt when a video changes resolution")
	}
	graph := args[slices.Index(args, "-filter_complex")+1]
	for _, want := range []string{
		"aresample=async=1000:first_pts=0,asplit=2[a0][aclock]",
		"[aclock]showwaves=s=160x90:r=30,setpts=N/(30*TB),scale=w=1280:h=720",
		"[0:v:0]loop=loop=-1:size=1:start=0",
		"[canvas][tiles]overlay=shortest=1[p0]",
		"[0:v:1]trim=start_frame=41,scale=w=618:h=348:force_original_aspect_ratio=decrease",
		"[p0][f0]overlay=x=18+(618-w)/2:y=8+(348-h)/2[p1]",
		"[0:v:2]scale=w=618:h=348",
		"[p1][f1]overlay=x=644+(618-w)/2:y=8+(348-h)/2[p2]",
		"[p2]split=1[vs0]",
	} {
		if !strings.Contains(graph, want) {
			t.Errorf("the graph lacks %q:\n%s", want, graph)
		}
	}
	plain := ffmpegArgs(&testLadder, inputPlan{format: "mpegts", hasVideo: true, audioInputs: 1}, encoderPlan{gpu: []bool{false}})
	if slices.Contains(plain, "-reinit_filter") || strings.Contains(plain[slices.Index(plain, "-filter_complex")+1], "aclock") {
		t.Fatal("an ingest source is composed")
	}
}

func TestComposeGraphLaysTheTagsOverTheCameras(t *testing.T) {
	plan := composePlan{width: 1280, height: 720, videos: []composedVideo{
		{place: rect{0, 0, 1024, 720}},
		{place: rect{1032, 8, 240, 134}, tag: &bandTag{from: rect{0, 720, 96, 32}, x: 1038, y: 104}}}}
	args := ffmpegArgs(&testLadder, inputPlan{format: "matroska", hasVideo: true, audioInputs: 8, compose: &plan},
		encoderPlan{gpu: []bool{false}})
	input := slices.Index(args, "pipe:0")
	if reinit := slices.Index(args, "-reinit_filter"); reinit < 0 || reinit > input || args[reinit+1] != "0" {
		t.Fatal("a composed program's graph is rebuilt when a video changes resolution")
	}
	graph := args[slices.Index(args, "-filter_complex")+1]
	filters := strings.Split(graph, ";")
	for _, want := range []string{
		"[0:v:0]split=2[frame][cut0]",
		"[frame]crop=w=1280:h=720:x=0:y=0,loop=loop=-1:size=1:start=0,setpts=N/(30*TB),setsar=1,format=yuv420p[tiles]",
		"[canvas][tiles]overlay=shortest=1[p0]",
		"[p0][f0]overlay=x=0+(1024-w)/2:y=0+(720-h)/2[p1]",
		"[p1][f1]overlay=x=1032+(240-w)/2:y=8+(134-h)/2[c1]",
		"[cut0]crop=w=96:h=32:x=0:y=720,loop=loop=-1:size=1:start=0,setpts=N/(30*TB),setsar=1,format=yuv420p[t0]",
		"[c1][t0]overlay=x=1038:y=104:shortest=1[p2]",
		"[p2]split=1[vs0]",
	} {
		if !slices.Contains(filters, want) {
			t.Errorf("the graph lacks %q:\n%s", want, graph)
		}
	}
	audio := func(filters []string) []string {
		return slices.DeleteFunc(slices.Clone(filters), func(filter string) bool {
			return !strings.Contains(filter, ":a:") && !strings.HasPrefix(filter, "[amixed]")
		})
	}
	untagged := plan
	untagged.videos = []composedVideo{plan.videos[0], {place: plan.videos[1].place}}
	plain := ffmpegArgs(&testLadder, inputPlan{format: "matroska", hasVideo: true, audioInputs: 8, compose: &untagged},
		encoderPlan{gpu: []bool{false}})
	if got, want := audio(filters), audio(strings.Split(plain[slices.Index(plain, "-filter_complex")+1], ";")); len(want) != 2 || !slices.Equal(got, want) {
		t.Fatalf("the audio filters with tags are %v, want %v", got, want)
	}
}

func TestARunLaysTheCameraTagsOverTheCameras(t *testing.T) {
	s := newStage(t)
	join(t, s.c, "p1", "Robin Hale", 1)
	join(t, s.c, "p2", "Ada", 2)
	publish(t, s.c, camera("cam1", "p1"))
	publish(t, s.c, microphone("mic2", "p2"))
	s.sending["cam1"] = true
	s.until(1000, nil)
	s.check()
	if len(s.runs) != 1 {
		t.Fatalf("%d runs, want one", len(s.runs))
	}
	run := s.runs[0]
	plan := run.run.composePlan()
	if len(plan.videos) != 1 || plan.videos[0].tag == nil {
		t.Fatalf("the run lays out %+v, want the camera with its tag", plan.videos)
	}
	tag := plan.videos[0].tag
	place := plan.videos[0].place
	if _, tiles := s.c.places(run.run.layout); place != insideBorder(tiles[0], 1280, 720) {
		t.Fatalf("the camera is laid at %+v, want the inside of its tile's border %+v", place, insideBorder(tiles[0], 1280, 720))
	}
	if tag.x < place.x || tag.y+tag.from.h > place.y+place.h || tag.from.y < 720 {
		t.Fatalf("the camera's tag %+v is not at the bottom left of %+v from the band", tag, place)
	}
	var picture []byte
	for _, block := range run.blocks {
		if block.track == pictureTrack {
			picture = block.data
		}
	}
	decoded, err := jpeg.Decode(bytes.NewReader(picture))
	if err != nil {
		t.Fatal(err)
	}
	declared := run.run.tracks()[0]
	if decoded.Bounds().Dx() != 1280 || decoded.Bounds().Dy() != run.run.pictureHeight ||
		declared.width != 1280 || int(declared.height) != run.run.pictureHeight || run.run.pictureHeight < tag.from.y+tag.from.h {
		t.Fatalf("the picture is %v, declared %dx%d, want 1280 wide and as high as its band (%d)",
			decoded.Bounds(), declared.width, declared.height, run.run.pictureHeight)
	}
}

func TestFillerInputsAreReadInRealTime(t *testing.T) {
	args := ffmpegArgs(&testLadder, inputPlan{format: "mpegts"}, encoderPlan{gpu: []bool{false}})
	var fillers int
	for i, arg := range args {
		if arg != "lavfi" {
			continue
		}
		fillers++
		if i < 2 || args[i-1] != "-f" || args[i-2] != "-re" {
			t.Errorf("filler input %q is not read in real time: %v", args[i+2], args[max(0, i-2):i+3])
		}
	}
	if fillers != 2 {
		t.Fatalf("%d filler inputs, want a video and an audio one", fillers)
	}
	if i := slices.Index(args, "pipe:0"); slices.Contains(args[:i], "-re") {
		t.Fatal("the live input is read with -re")
	}
}

func TestMatroskaClustersOpenAtVideoKeyFrames(t *testing.T) {
	var out bytes.Buffer
	mkv := &mkvWriter{w: &out}
	tracks := []mkvTrack{{number: pictureTrack, video: true, codecID: "V_MJPEG", width: 1280, height: 720},
		{number: 2, video: true, codecID: "V_VP8", width: 640, height: 360},
		{number: 3, video: true, codecID: "V_VP8", width: 640, height: 360},
		{number: audioTrackBase, codecID: "A_OPUS", codecPrivate: opusHead(2), channels: 2}}
	if err := mkv.writeHeader(tracks); err != nil {
		t.Fatal(err)
	}
	clusters := func() int { return bytes.Count(out.Bytes(), idCluster) }
	write := func(track uint64, at int64, key bool) {
		if err := mkv.writeBlock(track, at, key, []byte{1, 2}); err != nil {
			t.Fatal(err)
		}
	}
	write(pictureTrack, 0, true)
	write(audioTrackBase, 0, true)
	write(audioTrackBase, 20, true)
	write(2, 30, false)
	if got := clusters(); got != 1 {
		t.Fatalf("%d clusters after audio and a delta frame, want 1", got)
	}
	write(3, 40, true)
	write(2, 60, true)
	if got := clusters(); got != 3 {
		t.Fatalf("%d clusters after two video key frames, want 3", got)
	}
}

func stubEncoder(t *testing.T) *Role {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in encoder is a shell script")
	}
	script := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ladder := testLadder
	return &Role{env: &broadcast.Env{Config: broadcast.Config{Transcode: broadcast.TranscodeConfig{Runtime: "local", FFmpeg: script, GPU: "off"}}},
		ladder: &ladder, composeSlots: 1, device: -1}
}

func TestEncodeRunEndsWithItsLayout(t *testing.T) {
	c, _ := testComposer(t)
	c.role = stubEncoder(t)
	join(t, c, "p1", "Ada", 1)
	publish(t, c, microphone("mic1", "p1"))
	first, err := c.firstLayout(context.Background())
	if err != nil || first == nil {
		t.Fatalf("first layout %v, %v", first, err)
	}
	done := make(chan error, 1)
	go func() { done <- c.encodeRun(context.Background(), nil, *first) }()
	time.Sleep(200 * time.Millisecond)
	join(t, c, "p2", "Grace", 2)
	publish(t, c, microphone("mic2", "p2"))
	var next *layoutSwitch
	select {
	case err := <-done:
		if !errors.As(err, &next) || len(next.layout.tiles) != 2 {
			t.Fatalf("the run ended with %v, want the switch to two tiles", err)
		}
	case <-time.After(encoderDrain + layoutDwellMS*time.Millisecond + 5*time.Second):
		t.Fatal("the run did not end at the layout change")
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- c.encodeRun(ctx, nil, layoutSwitch{layout: next.layout, at: c.elapsed()}) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("the run ended at the session's end with %v", err)
	}

	failure := errors.New("sfu connection failed")
	go func() {
		done <- c.encodeRun(context.Background(), nil, layoutSwitch{layout: next.layout, at: c.elapsed()})
	}()
	time.Sleep(100 * time.Millisecond)
	c.failed <- failure
	if err := <-done; !errors.Is(err, failure) {
		t.Fatalf("the run ended with %v, want %v", err, failure)
	}
}
