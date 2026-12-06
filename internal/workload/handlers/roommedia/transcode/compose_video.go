package transcode

import (
	"slices"
	"strings"
	"sync"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

const (
	videoSlots       = 2 * maxTiles
	layerStallMS     = 1000
	videoStallMS     = 2000
	keyRequestMS     = 1000
	videoQueueFrames = 256
	videoQueueBytes  = 8 << 20
	videoGOPFrames   = 300
	videoGOPBytes    = 8 << 20
	gopRefreshFrames = 240
	gopRefreshBytes  = 6 << 20
)

type videoSlot struct {
	mid       string
	mu        sync.Mutex
	clock     mediaClock
	ssrc      webrtc.SSRC
	trackID   string
	spatial   int64
	framed    bool
	lastFrame int64
	keyAsked  int64
	asked     bool
}

func newVideoSlot(mid string) *videoSlot { return &videoSlot{mid: mid, clock: newMediaClock(90000)} }

func (s *videoSlot) flowing(now int64) bool {
	return s.trackID != "" && s.framed && now-s.lastFrame < layerStallMS
}

type videoFrame struct {
	at    int64
	key   bool
	codec string
	data  []byte
}

type videoFeed struct {
	trackID    string
	active     *videoSlot
	queue      []videoFrame
	queueBytes int
	gop        []videoFrame
	gopBytes   int
	config     videoFrame
	lastFrame  int64
}

func (f *videoFeed) ready(now int64) bool {
	return f.config.data != nil && now-f.lastFrame < videoStallMS
}

func (f *videoFeed) better(slot *videoSlot, now int64) bool {
	return f.active == nil || !f.active.flowing(now) || slot.spatial > f.active.spatial
}

func (f *videoFeed) keyAfter(since int64) (int64, bool) {
	for _, frame := range f.queue {
		if frame.key && frame.at > since {
			return frame.at, true
		}
	}
	return 0, false
}

func (f *videoFeed) opensBy(t int64) bool {
	if f.gop != nil {
		return true
	}
	for _, frame := range f.queue {
		if frame.key && frame.at <= t {
			return true
		}
	}
	return false
}

func (f *videoFeed) play(limit int64) []videoFrame {
	n := 0
	for n < len(f.queue) && f.queue[n].at <= limit {
		n++
	}
	played := f.queue[:n]
	for _, frame := range played {
		f.queueBytes -= len(frame.data)
		f.played(frame)
	}
	f.queue = f.queue[n:]
	return played
}

func (f *videoFeed) played(frame videoFrame) {
	switch {
	case frame.key:
		f.gop, f.gopBytes = append(f.gop[:0:0], frame), len(frame.data)
	case f.gop == nil:
	case len(f.gop) >= videoGOPFrames || f.gopBytes+len(frame.data) > videoGOPBytes:
		f.gop, f.gopBytes = nil, 0
	default:
		f.gop, f.gopBytes = append(f.gop, frame), f.gopBytes+len(frame.data)
	}
}

type feedWant struct {
	track  mc.Track
	width  int64
	layers int
}

type programLayer struct {
	rid     *string
	spatial int64
}

func layerWidth(layer mc.SimulcastLayer) int64 {
	if layer.Width > 0 {
		return layer.Width
	}
	return 320 << min(max(layer.Spatial, 0), 2)
}

func feedLayers(track mc.Track, width int64, budget int) []programLayer {
	if len(track.Layers) == 0 {
		return []programLayer{{}}
	}
	layers := slices.Clone(track.Layers)
	slices.SortStableFunc(layers, func(a, b mc.SimulcastLayer) int { return int(b.Spatial - a.Spatial) })
	top := 0
	for i, layer := range layers {
		if layerWidth(layer) >= width {
			top = i
		}
	}
	layers = layers[top:min(len(layers), top+budget)]
	out := make([]programLayer, 0, len(layers))
	for _, layer := range layers {
		rid := layer.RID
		out = append(out, programLayer{rid: &rid, spatial: layer.Spatial})
	}
	return out
}

func (c *composer) bindFeeds(wants []feedWant) {
	type layerKey struct {
		track   string
		spatial int64
	}
	missing := map[layerKey]programLayer{}
	var order []layerKey
	wanted := map[string]bool{}
	for _, want := range wants {
		id := want.track.TrackID
		wanted[id] = true
		if c.feeds[id] == nil {
			c.feeds[id] = &videoFeed{trackID: id}
		}
		for _, layer := range feedLayers(want.track, want.width, want.layers) {
			key := layerKey{id, layer.spatial}
			missing[key] = layer
			order = append(order, key)
		}
	}
	var free []*videoSlot
	for _, slot := range c.video {
		key := layerKey{slot.trackID, slot.spatial}
		if _, ok := missing[key]; ok && slot.trackID != "" {
			delete(missing, key)
			continue
		}
		free = append(free, slot)
	}
	for _, key := range order {
		layer, ok := missing[key]
		if !ok || len(free) == 0 {
			continue
		}
		slot := free[0]
		free = free[1:]
		c.releaseSlot(slot)
		mid := slot.mid
		c.command(mc.SubscribeCommand{CommandHeader: mc.CommandHeader{Type: "subscribe", ID: c.nextID()},
			TrackID: key.track, MID: &mid, RID: layer.rid})
		slot.trackID, slot.spatial = key.track, layer.spatial
	}
	for _, slot := range free {
		c.releaseSlot(slot)
	}
	for id := range c.feeds {
		if wanted[id] {
			continue
		}
		delete(c.feeds, id)
		if _, published := c.tracks[id]; published {
			c.command(mc.UnsubscribeCommand{CommandHeader: mc.CommandHeader{Type: "unsubscribe", ID: c.nextID()}, TrackID: id})
		}
	}
}

func (c *composer) releaseSlot(slot *videoSlot) {
	if feed := c.feeds[slot.trackID]; feed != nil && feed.active == slot {
		feed.active = nil
	}
	slot.trackID, slot.framed, slot.asked = "", false, false
}

func (c *composer) onVideoFrame(slot *videoSlot, frame videoFrame, arrival int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	feed := c.feeds[slot.trackID]
	if slot.trackID == "" || feed == nil {
		return
	}
	slot.framed, slot.lastFrame, feed.lastFrame = true, arrival, arrival
	if slot != feed.active {
		if !frame.key || !feed.better(slot, arrival) {
			return
		}
		feed.active = slot
	}
	if frame.key {
		feed.config = frame
	}
	feed.queue, feed.queueBytes = append(feed.queue, frame), feed.queueBytes+len(frame.data)
	for len(feed.queue) > videoQueueFrames || len(feed.queue) > 1 && feed.queueBytes > videoQueueBytes {
		feed.queueBytes -= len(feed.queue[0].data)
		feed.played(feed.queue[0])
		feed.queue = feed.queue[1:]
	}
}

func (c *composer) maintainVideo(now int64, run *programRun) {
	c.mu.Lock()
	var asks []uint32
	ask := func(slot *videoSlot) {
		if slot != nil && slot.ssrc != 0 && (!slot.asked || now-slot.keyAsked >= keyRequestMS) {
			slot.asked, slot.keyAsked = true, now
			asks = append(asks, uint32(slot.ssrc))
		}
	}
	keyLayer := func(feed *videoFeed) *videoSlot {
		if feed.active != nil && feed.active.flowing(now) {
			return feed.active
		}
		return c.bestLayer(feed, now)
	}
	for _, feed := range c.feeds {
		if best := c.bestLayer(feed, now); best != nil && best != feed.active && feed.better(best, now) {
			ask(best)
		}
		if len(feed.gop) >= gopRefreshFrames || feed.gopBytes >= gopRefreshBytes {
			ask(keyLayer(feed))
		}
	}
	if pending := c.pending; pending != nil && pending.at == 0 {
		for _, id := range pending.layout.videos() {
			if feed := c.feeds[id]; feed != nil && !feed.opensBy(pending.since) {
				if _, ok := feed.keyAfter(pending.since); !ok {
					ask(keyLayer(feed))
				}
			}
		}
	}
	if run != nil {
		for _, shown := range run.feeds {
			if !shown.started {
				ask(keyLayer(shown.feed))
			}
		}
	}
	pc := c.pc
	c.mu.Unlock()
	if len(asks) > 0 && pc != nil {
		packets := make([]rtcp.Packet, 0, len(asks))
		for _, ssrc := range asks {
			packets = append(packets, &rtcp.PictureLossIndication{MediaSSRC: ssrc})
		}
		go func() { _ = pc.WriteRTCP(packets) }()
	}
}

func (c *composer) bestLayer(feed *videoFeed, now int64) *videoSlot {
	var best *videoSlot
	for _, slot := range c.video {
		if slot.trackID == feed.trackID && slot.flowing(now) && (best == nil || slot.spatial > best.spatial) {
			best = slot
		}
	}
	return best
}

func (c *composer) takeVideo(run *programRun, limit int64) []mediaBlock {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []mediaBlock
	shown := map[*videoFeed]bool{}
	for _, video := range run.feeds {
		shown[video.feed] = true
		for _, frame := range video.carried {
			out = append(out, mediaBlock{track: video.track, at: run.start, key: frame.key, data: frame.data})
		}
		video.carried = nil
		for _, frame := range video.feed.play(limit) {
			if !video.started {
				if !frame.key || frame.at < run.start {
					continue
				}
				video.started = true
			}
			at := max(frame.at, video.written+1)
			video.written = at
			out = append(out, mediaBlock{track: video.track, at: at, key: frame.key, data: frame.data})
		}
	}
	for _, feed := range c.feeds {
		if !shown[feed] {
			feed.play(limit)
		}
	}
	return out
}

func (c *composer) readVideo(slot *videoSlot, remote *webrtc.TrackRemote) {
	mime := strings.ToLower(remote.Codec().MimeType)
	var depacketizer rtp.Depacketizer
	codec := ""
	switch mime {
	case strings.ToLower(webrtc.MimeTypeVP8):
		depacketizer, codec = &codecs.VP8Packet{}, "vp8"
	case strings.ToLower(webrtc.MimeTypeVP9):
		depacketizer, codec = &codecs.VP9Packet{}, "vp9"
	case strings.ToLower(webrtc.MimeTypeH264):
		depacketizer, codec = &codecs.H264Packet{}, "h264"
	default:
		return
	}
	builder := samplebuilder.New(512, depacketizer, 90000)
	var stream usage.Stream
	for {
		packet, attributes, err := remote.ReadRTP()
		if err != nil {
			return
		}
		if c.meter.Received(&stream, packet, attributes) {
			continue
		}
		arrival := c.elapsed()
		slot.mu.Lock()
		slot.clock.note(packet.Timestamp, arrival)
		slot.mu.Unlock()
		builder.Push(packet)
		for sample := builder.Pop(); sample != nil; sample = builder.Pop() {
			if len(sample.Data) == 0 {
				continue
			}
			data, key := sample.Data, false
			switch codec {
			case "vp8":
				key = data[0]&0x01 == 0
			case "vp9":
				key = vp9KeyFrame(data)
			case "h264":
				var au h264.AnnexB
				if au.Unmarshal(data) != nil || len(au) == 0 {
					continue
				}
				key = h264.IsRandomAccess(au)
				avcc, err := h264.AVCC(au).Marshal()
				if err != nil {
					continue
				}
				data = avcc
			}
			slot.mu.Lock()
			at := slot.clock.time(sample.PacketTimestamp)
			slot.mu.Unlock()
			c.onVideoFrame(slot, videoFrame{at: at, key: key, codec: codec, data: data}, arrival)
		}
	}
}
