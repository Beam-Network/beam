package transcode

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/pion/webrtc/v4"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

var testLadder = mc.TranscodeLadder{GOPMS: 2000,
	Video: []mc.VideoRendition{{RenditionID: "720p", Codec: "h264", Width: 1280, Height: 720, FPSMax: 30, BitrateBPS: 2_500_000}},
	Audio: []mc.AudioRendition{{RenditionID: "audio", Codec: "aac", BitrateBPS: 128_000, Channels: 2, SampleRate: 48_000}}}

func testComposer(t *testing.T) (*composer, *audioSlot) {
	t.Helper()
	ladder := testLadder
	c := newComposer(&Role{ladder: &ladder, composeSlots: minAudioSlots}, mc.TopologyNode{})
	audio := newAudioSlot(audioTrackBase)
	c.audioMIDs, c.slots["a0"] = []string{"a0"}, audio
	for i := range videoSlots {
		slot := newVideoSlot(fmt.Sprintf("v%d", i))
		slot.ssrc = webrtc.SSRC(1000 + i)
		c.video = append(c.video, slot)
	}
	return c, audio
}

func send(t *testing.T, c *composer, event any) {
	t.Helper()
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	c.onEvent(data)
}

func join(t *testing.T, c *composer, id, name string, joined int64) {
	t.Helper()
	participant := mc.Participant{ParticipantID: id, JoinedAtMS: joined}
	if name != "" {
		participant.Name = &name
	}
	send(t, c, mc.ParticipantEvent{EventHeader: mc.EventHeader{Type: "participant_joined"}, Participant: participant})
}

func camera(id, participant string) mc.Track {
	return mc.Track{TrackID: id, ParticipantID: participant, Kind: "video", Source: "camera", Codec: "vp8",
		Layers: []mc.SimulcastLayer{{RID: "q", Spatial: 0}, {RID: "h", Spatial: 1}, {RID: "f", Spatial: 2}}}
}

func microphone(id, participant string) mc.Track {
	return mc.Track{TrackID: id, ParticipantID: participant, Kind: "audio", Source: "microphone", Codec: "opus"}
}

func publish(t *testing.T, c *composer, track mc.Track) {
	t.Helper()
	send(t, c, mc.TrackPublishedEvent{EventHeader: mc.EventHeader{Type: "track_published"}, Track: track})
}

func mute(t *testing.T, c *composer, track mc.Track, muted bool) {
	t.Helper()
	send(t, c, mc.TrackMutedEvent{EventHeader: mc.EventHeader{Type: "track_muted"}, TrackID: track.TrackID,
		ParticipantID: track.ParticipantID, Muted: muted})
}

func layerSlot(c *composer, track string, spatial int64) *videoSlot {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, slot := range c.video {
		if slot.trackID == track && slot.spatial == spatial {
			return slot
		}
	}
	return nil
}

func videoData(spatial, capture int64) []byte {
	return []byte{byte(spatial), byte(capture), byte(capture >> 8), byte(capture >> 16)}
}

func videoCapture(data []byte) int64 {
	return int64(data[1]) | int64(data[2])<<8 | int64(data[3])<<16
}

func jitter(n, limit int64) int64 {
	if n%10 == 0 {
		return 0
	}
	return (n*7919 + 13) % limit
}

func TestMediaClockRemovesJitter(t *testing.T) {
	clock := newMediaClock(48000)
	base := uint32(0xffff_f000)
	for k := range int64(300) {
		ts := base + uint32(960*k)
		arrival := 1000 + 20*k + jitter(k, 80)
		clock.note(ts, arrival)
		if got := clock.time(ts); got != 1000+20*k {
			t.Fatalf("packet %d at %d, want %d", k, got, 1000+20*k)
		}
	}
	jumped := base + uint32(960*300) + 48000*10
	clock.note(jumped, 7000)
	if got := clock.time(jumped); got != 7000 {
		t.Fatalf("after a jump the packet is at %d, want its arrival 7000", got)
	}
}

func opusPacket(n int64) []byte { return []byte{0xf8, byte(n), byte(n >> 8), byte(n >> 16)} }

func packetNumber(data []byte) (int64, bool) {
	if len(data) != 4 {
		return 0, false
	}
	return int64(data[1]) | int64(data[2])<<8 | int64(data[3])<<16, true
}

func TestAudioGridPlacesPacketsByTheirTime(t *testing.T) {
	slot := newAudioSlot(2)
	arrivals := map[int64]int64{}
	for k := range int64(150) {
		arrivals[k] = 40 + 20*k + jitter(k, 60)
	}
	for k := int64(40); k < 48; k++ {
		arrivals[k] = arrivals[48]
	}
	arrivals[100] += 400
	var blocks []mediaBlock
	slot.begin(40)
	for now := int64(0); now <= 40+20*150+playoutDelayMS; now += 5 {
		for k, arrival := range arrivals {
			if arrival > now-5 && arrival <= now {
				slot.push(uint32(5000+960*k), arrival, opusPacket(k))
			}
		}
		if now%20 == 0 {
			blocks = append(blocks, slot.fill(now-playoutDelayMS)...)
		}
	}
	for _, block := range blocks {
		k := (block.at - 40) / 20
		if k < 0 || k >= 150 {
			continue
		}
		got, ok := packetNumber(block.data)
		switch {
		case k == 100 && ok:
			t.Errorf("position %d carries packet %d, want silence for the late packet", block.at, got)
		case k != 100 && (!ok || got != k):
			t.Errorf("position %d carries %v (packet %d, %v), want packet %d", block.at, block.data, got, ok, k)
		}
	}
}

func TestProgramKeepsAudioAndVideoInSync(t *testing.T) {
	c, audio := testComposer(t)
	join(t, c, "p1", "Ada", 1)
	publish(t, c, camera("cam", "p1"))
	q := layerSlot(c, "cam", 0)
	if q == nil {
		t.Fatal("the camera's q layer is not received")
	}
	type event struct {
		arrival, capture int64
		video, key       bool
	}
	var events []event
	for capture := int64(0); capture < 6000; capture += 20 {
		events = append(events, event{arrival: capture + 40 + jitter(capture/20, 60), capture: capture})
	}
	for n := int64(0); n*100/3 < 6000; n++ {
		capture := n * 100 / 3
		events = append(events, event{arrival: capture + 40 + jitter(n, 60), capture: capture, video: true, key: n%30 == 0})
	}
	slices.SortStableFunc(events, func(a, b event) int { return int(a.arrival - b.arrival) })

	arrived := map[int64]event{}
	emitted := int64(0)
	videoTS := func(capture int64) uint32 { return uint32(777_000) + uint32(90*capture) }
	var run *programRun
	var blocks []mediaBlock
	next := 0
	for now := int64(0); now <= 6500; now += 5 {
		for ; next < len(events) && events[next].arrival <= now; next++ {
			e := events[next]
			if !e.video {
				audio.push(uint32(123_456)+uint32(48*e.capture), e.arrival, opusPacket(e.capture))
				continue
			}
			q.clock.note(videoTS(e.capture), e.arrival)
			arrived[e.capture] = e
		}
		for {
			e, ok := arrived[emitted*100/3]
			if !ok {
				break
			}
			emitted++
			c.onVideoFrame(q, videoFrame{at: q.clock.time(videoTS(e.capture)), key: e.key, codec: "vp8", data: videoData(0, e.capture)}, now)
		}
		if now%20 != 0 {
			continue
		}
		if run == nil {
			if _, first := c.plan(nil, now-playoutDelayMS, now); first != nil {
				run = c.program(*first)
			}
			continue
		}
		flushed, switched := run.flush(now-playoutDelayMS, now)
		if switched != nil {
			t.Fatalf("the layout switched to %s", switched.layout.describe())
		}
		blocks = append(blocks, flushed...)
	}
	if run == nil || len(run.feeds) != 1 {
		t.Fatal("the program never showed the camera's q layer")
	}
	lowest, highest := int64(1<<62), int64(-1<<62)
	var videoFrames, audioFrames, last int64
	for i, block := range blocks {
		if i > 0 && block.at < last {
			t.Fatalf("block %d at %d after %d: the program goes back in time", i, block.at, last)
		}
		last = block.at
		var capture int64
		switch block.track {
		case pictureTrack:
			continue
		case firstFeedTrack:
			capture = videoCapture(block.data)
			videoFrames++
			if block.at == run.start {

				continue
			}
		default:
			number, ok := packetNumber(block.data)
			if !ok {
				continue
			}
			capture = number
			audioFrames++
		}
		lowest, highest = min(lowest, block.at-capture), max(highest, block.at-capture)
	}
	if videoFrames != 180 || audioFrames < 290 {
		t.Fatalf("%d video and %d audio frames written, want the capture from its first frame", videoFrames, audioFrames)
	}
	if highest-lowest > opusFrameMS {
		t.Fatalf("capture-to-program offsets span %d..%d ms, want within %d ms", lowest, highest, opusFrameMS)
	}
}

func TestFeedMovesUpAndDownTheLayers(t *testing.T) {
	c, _ := testComposer(t)
	join(t, c, "p1", "Ada", 1)
	publish(t, c, camera("cam", "p1"))
	layers := map[string]*videoSlot{"q": layerSlot(c, "cam", 0), "h": layerSlot(c, "cam", 1), "f": layerSlot(c, "cam", 2)}
	for rid, slot := range layers {
		if slot == nil {
			t.Fatalf("the camera alone in the frame does not receive its %s layer", rid)
		}
	}
	feed := c.feeds["cam"]
	frame := func(slot *videoSlot, at int64, key bool) {
		c.onVideoFrame(slot, videoFrame{at: at, key: key, codec: "vp8", data: videoData(slot.spatial, at)}, at)
	}
	frame(layers["q"], 0, false)
	if feed.active != nil {
		t.Fatal("a delta frame chose a layer")
	}
	frame(layers["q"], 10, true)
	frame(layers["h"], 20, false)
	frame(layers["q"], 30, false)
	if feed.active != layers["q"] {
		t.Fatal("q's key frame did not start the feed")
	}
	frame(layers["h"], 40, true)
	frame(layers["q"], 50, false)
	frame(layers["h"], 60, false)
	if feed.active != layers["h"] {
		t.Fatal("the feed did not move up to h at its key frame")
	}
	frame(layers["f"], 70, true)
	frame(layers["h"], 80, false)
	if feed.active != layers["f"] {
		t.Fatal("the feed did not move up to f at its key frame")
	}

	for at := int64(100); at <= 1200; at += 100 {
		frame(layers["h"], at, false)
		frame(layers["q"], at+5, false)
	}
	c.maintainVideo(1200, nil)
	if !layers["h"].asked || layers["h"].keyAsked != 1200 {
		t.Fatal("the feed did not ask h, the best flowing layer, for a key frame")
	}
	frame(layers["h"], 1250, true)
	if feed.active != layers["h"] {
		t.Fatal("the feed did not move down to h when f stopped")
	}
	run := &programRun{c: c, feeds: []*runFeed{{feed: feed, track: firstFeedTrack, written: -1}}}
	var spatial []byte
	for _, block := range c.takeVideo(run, 2000) {
		spatial = append(spatial, block.data[0])
	}
	if want := []byte{0, 0, 1, 1, 2, 1}; !slices.Equal(spatial, want) {
		t.Fatalf("feed layers %v, want %v", spatial, want)
	}
}

func TestFeedKeepsItsOpenGOP(t *testing.T) {
	c, _ := testComposer(t)
	join(t, c, "p1", "Ada", 1)
	publish(t, c, camera("cam", "p1"))
	q, feed := layerSlot(c, "cam", 0), c.feeds["cam"]
	at := int64(0)
	send := func(n int, key bool) {
		for i := range n {
			at += 40
			c.onVideoFrame(q, videoFrame{at: at, key: key && i == 0, codec: "vp8", data: videoData(0, at)}, at)
		}
		feed.play(at)
	}
	send(gopRefreshFrames-1, true)
	c.maintainVideo(at, nil)
	if len(feed.gop) != gopRefreshFrames-1 || videoCapture(feed.gop[0].data) != 40 || !feed.gop[0].key || q.asked {
		t.Fatalf("open GOP of %d frames, key frame asked %v: want every frame since the key frame, none asked", len(feed.gop), q.asked)
	}
	send(1, false)
	c.maintainVideo(at, nil)
	if !q.asked || q.keyAsked != at {
		t.Fatal("a feed whose open GOP reached gopRefreshFrames did not ask for a key frame")
	}
	send(videoGOPFrames-gopRefreshFrames, false)
	if len(feed.gop) != videoGOPFrames {
		t.Fatalf("open GOP of %d frames, want %d", len(feed.gop), videoGOPFrames)
	}
	send(1, false)
	if feed.gop != nil || feed.opensBy(at) {
		t.Fatal("a GOP past videoGOPFrames is kept")
	}
	send(3, true)
	if len(feed.gop) != 3 || !feed.gop[0].key || videoCapture(feed.gop[0].data) != at-80 {
		t.Fatal("a key frame did not start a new open GOP")
	}
}

func TestFeedsReceiveTheLayersOfTheirPlace(t *testing.T) {
	c, _ := testComposer(t)
	join(t, c, "p1", "Ada", 1)
	join(t, c, "p2", "Grace", 2)
	publish(t, c, camera("cam1", "p1"))
	for spatial := range int64(3) {
		if layerSlot(c, "cam1", spatial) == nil {
			t.Fatalf("a camera alone in the frame does not receive layer %d", spatial)
		}
	}
	publish(t, c, camera("cam2", "p2"))
	for _, id := range []string{"cam1", "cam2"} {

		if layerSlot(c, id, 1) == nil || layerSlot(c, id, 0) == nil || layerSlot(c, id, 2) != nil {
			t.Fatalf("%s in a grid of two does not receive exactly h and q", id)
		}
	}
	send(t, c, mc.ParticipantLeftEvent{EventHeader: mc.EventHeader{Type: "participant_left"}, ParticipantID: "p2"})
	if c.feeds["cam2"] != nil || layerSlot(c, "cam2", 0) != nil {
		t.Fatal("the camera of a speaker who left is still received")
	}
}
