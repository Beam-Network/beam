package transcode

import (
	"context"
	"errors"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/webrtc/v4"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

const (
	minAudioSlots = 8
	maxAudioSlots = 64
	opusFrameMS   = 20
	welcomeWait   = 2 * time.Second
	encoderDrain  = 5 * time.Second
)

const (
	pictureTrack   = 1
	firstFeedTrack = 2
	audioTrackBase = 32
)

type composer struct {
	role          *Role
	slotCount     int
	parent        mc.TopologyNode
	pc            *webrtc.PeerConnection
	events        *webrtc.DataChannel
	start         time.Time
	failed        chan error
	fail          sync.Once
	meter         *usage.Connection
	welcomed      chan struct{}
	welcome       sync.Once
	hasVideo      bool
	width, height int

	mu           sync.Mutex
	tracks       map[string]mc.Track
	participants map[string]mc.Participant
	spoke        map[string]int64
	audioMIDs    []string
	audioBinding map[string]string
	slots        map[string]*audioSlot
	commandID    int
	video        []*videoSlot
	feeds        map[string]*videoFeed
	pending      *pendingSwitch
	played       bool
}

func newComposer(r *Role, parent mc.TopologyNode) *composer {
	width, height := canvasSize(r.ladder)
	return &composer{role: r, slotCount: r.composeSlots, parent: parent, start: time.Now(), failed: make(chan error, 1),
		welcomed: make(chan struct{}), hasVideo: len(r.ladder.Video) > 0, width: width, height: height,
		tracks: map[string]mc.Track{}, participants: map[string]mc.Participant{}, spoke: map[string]int64{},
		audioBinding: map[string]string{}, slots: map[string]*audioSlot{}, feeds: map[string]*videoFeed{}}
}

func (c *composer) failWith(err error) {
	c.fail.Do(func() { c.failed <- err })
}

func (c *composer) nodeID() string {
	if c.role == nil || c.role.node == nil {
		return ""
	}
	return c.role.node.NodeID
}

func (r *Role) runFromSFU(ctx context.Context, parent mc.TopologyNode) error {
	if r.node.Topology().Protection.Mode == "e2ee" {
		return errors.New("an e2ee session cannot be transcoded")
	}
	if r.source {
		return errors.New("a source ladder copies one ingest source; an sfu composition is encoded")
	}
	runCtx, cancel := r.parentWatch(ctx, parent)
	defer cancel()
	whep := broadcast.Endpoint(parent, "whep")
	if whep == "" {
		return errors.New("sfu parent announces no WHEP endpoint")
	}
	if r.composeSlots == 0 {
		r.composeSlots = minAudioSlots
	}
	c := newComposer(r, parent)
	identity := broadcast.StringPtr(mc.NodeIdentityPrefix + parent.NodeID)
	c.meter = r.env.Usage.OpenWith(usage.ConnectionInfo{Identity: identity, Direction: broadcast.DirectionIngress,
		Transport: broadcast.TransportUpstream, Detached: true, Versions: usage.OnlyV2}).Meter()
	defer c.meter.Close()
	if err := c.connect(runCtx, whep); err != nil {
		return err
	}
	defer c.pc.Close()
	upstream := r.env.Usage.OpenWith(usage.ConnectionInfo{Identity: identity, Direction: broadcast.DirectionIngress,
		Transport: broadcast.TransportUpstream, Versions: usage.OnlyV1})
	defer upstream.Close()

	select {
	case <-runCtx.Done():
		return nil
	case err := <-c.failed:
		return err
	case <-c.welcomed:
	case <-time.After(welcomeWait):
	}
	next, err := c.firstLayout(runCtx)
	for next != nil && err == nil {
		err = c.encodeRun(runCtx, upstream, *next)
		next = nil
		if !errors.As(err, &next) {
			return err
		}
		err = nil
	}
	return err
}

func (c *composer) firstLayout(ctx context.Context) (*layoutSwitch, error) {
	ticker := time.NewTicker(opusFrameMS * time.Millisecond)
	defer ticker.Stop()
	for {
		now := c.elapsed()
		if _, next := c.plan(nil, now-playoutDelayMS, now); next != nil {
			return next, nil
		}
		c.maintainVideo(now, nil)
		select {
		case <-ctx.Done():
			return nil, nil
		case err := <-c.failed:
			return nil, err
		case <-ticker.C:
		}
	}
}

func (c *composer) encodeRun(ctx context.Context, upstream *broadcast.Connection, next layoutSwitch) error {
	r := c.role
	run := c.program(next)
	reader, writer := io.Pipe()
	defer reader.Close()
	mkv := &mkvWriter{w: &meteredWriter{w: writer, usage: upstream, total: &r.env.IngressB}}
	plan := inputPlan{format: "matroska", hasVideo: c.hasVideo, audioInputs: c.slotCount, compose: run.composePlan()}
	encodeCtx, stopEncoder := context.WithCancel(ctx)
	defer stopEncoder()
	writeCtx, stopWriter := context.WithCancel(ctx)
	defer stopWriter()
	encodeDone := make(chan error, 1)
	go func() { encodeDone <- r.encode(encodeCtx, reader, plan) }()
	writeErr := make(chan error, 1)
	go func() { writeErr <- c.write(writeCtx, mkv, run) }()
	var result error
	wrote := false
	select {
	case <-ctx.Done():
	case result = <-c.failed:
	case result = <-writeErr:
		wrote = true
	case err := <-encodeDone:
		stopWriter()
		_ = writer.Close()
		<-writeErr
		return err
	}
	stopWriter()
	cause := result
	var switched *layoutSwitch
	if errors.As(result, &switched) {
		cause = nil
	}
	_ = writer.CloseWithError(cause)
	if !wrote {
		<-writeErr
	}
	select {
	case <-encodeDone:
	case <-time.After(encoderDrain):
		stopEncoder()
		<-encodeDone
	}
	return result
}

func (c *composer) write(ctx context.Context, mkv *mkvWriter, run *programRun) error {
	if err := mkv.writeHeader(run.tracks()); err != nil {
		return err
	}
	ticker := time.NewTicker(opusFrameMS * time.Millisecond)
	defer ticker.Stop()
	for {
		now := c.elapsed()
		blocks, next := run.flush(now-playoutDelayMS, now)
		for _, block := range blocks {
			if err := mkv.writeBlock(block.track, block.at, block.key, block.data); err != nil {
				return err
			}
		}
		if next != nil {
			return next
		}
		c.maintainVideo(now, run)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type programRun struct {
	c             *composer
	layout        layout
	start         int64
	picture       []byte
	pictureHeight int
	feeds         []*runFeed
	slots         []*audioSlot
}

type runFeed struct {
	feed    *videoFeed
	track   uint64
	place   rect
	tag     *bandTag
	config  videoFrame
	carried []videoFrame
	hidden  int
	started bool
	written int64
}

func (c *composer) program(next layoutSwitch) *programRun {
	run := &programRun{c: c, layout: next.layout, start: next.at}
	if c.hasVideo {
		screen, places := c.places(next.layout)
		stage := drawStage(c.width, c.height, next.layout, screen, places)
		run.picture, run.pictureHeight = stage.jpeg, stage.height
		c.mu.Lock()
		track := uint64(firstFeedTrack)
		show := func(id string, place rect, tag *bandTag) {
			feed := c.feeds[id]
			if feed == nil || feed.config.data == nil {
				return
			}
			feed.play(next.at - 1)
			shown := &runFeed{feed: feed, track: track, place: place, tag: tag, config: feed.config, written: next.at - 1}
			if len(feed.gop) > 0 {
				shown.carried, shown.config = slices.Clone(feed.gop), feed.gop[0]
				shown.hidden, shown.started, shown.written = len(feed.gop)-1, true, next.at
			}
			run.feeds = append(run.feeds, shown)
			track++
		}
		if next.layout.screen != "" {
			show(next.layout.screen, screen, nil)
		}
		for i, tile := range next.layout.tiles {
			if tile.camera != "" {
				show(tile.camera, insideBorder(places[i], c.width, c.height), stage.tags[i])
			}
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	for _, mid := range c.audioMIDs {
		run.slots = append(run.slots, c.slots[mid])
	}
	resume := c.played
	c.played = true
	c.mu.Unlock()
	if !resume {
		for _, slot := range run.slots {
			slot.begin(next.at)
		}
	}
	return run
}

func (p *programRun) flush(horizon, now int64) ([]mediaBlock, *layoutSwitch) {
	limit, next := p.c.plan(p, horizon, now)
	var blocks []mediaBlock
	if p.picture != nil {
		blocks = append(blocks, mediaBlock{track: pictureTrack, at: p.start, key: true, data: p.picture})
		p.picture = nil
	}
	blocks = append(blocks, p.c.takeVideo(p, limit)...)
	for _, slot := range p.slots {
		blocks = append(blocks, slot.fill(limit)...)
	}
	sort.SliceStable(blocks, func(i, j int) bool { return blocks[i].at < blocks[j].at })
	return blocks, next
}

func (p *programRun) tracks() []mkvTrack {
	var tracks []mkvTrack
	if p.c.hasVideo {
		tracks = append(tracks, mkvTrack{number: pictureTrack, video: true, codecID: "V_MJPEG",
			width: uint64(p.c.width), height: uint64(p.pictureHeight)})
	}
	for _, shown := range p.feeds {
		tracks = append(tracks, videoTrack(shown.track, shown.config))
	}
	for _, slot := range p.slots {
		tracks = append(tracks, mkvTrack{number: slot.number, codecID: "A_OPUS", codecPrivate: opusHead(2), channels: 2})
	}
	return tracks
}

func (p *programRun) composePlan() *composePlan {
	if !p.c.hasVideo {
		return nil
	}
	plan := &composePlan{width: p.c.width, height: p.c.height}
	for _, shown := range p.feeds {
		plan.videos = append(plan.videos, composedVideo{place: shown.place, hidden: shown.hidden, tag: shown.tag})
	}
	return plan
}

func videoTrack(number uint64, config videoFrame) mkvTrack {
	track := mkvTrack{number: number, video: true, width: 1280, height: 720}
	switch config.codec {
	case "vp8":
		track.codecID = "V_VP8"
		if len(config.data) >= 10 {
			track.width = uint64(int(config.data[6])|int(config.data[7]&0x3f)<<8) & 0x3fff
			track.height = uint64(int(config.data[8])|int(config.data[9]&0x3f)<<8) & 0x3fff
		}
	case "vp9":
		track.codecID = "V_VP9"
	case "h264":
		track.codecID = "V_MPEG4/ISO/AVC"
		var au h264.AVCC
		if err := au.Unmarshal(config.data); err == nil {
			var sps, pps []byte
			for _, nalu := range au {
				switch h264.NALUType(nalu[0] & 0x1f) {
				case h264.NALUTypeSPS:
					sps = nalu
				case h264.NALUTypePPS:
					pps = nalu
				}
			}
			track.codecPrivate = avcConfiguration(sps, pps)
			var parsed h264.SPS
			if parsed.Unmarshal(sps) == nil {
				track.width, track.height = uint64(parsed.Width()), uint64(parsed.Height())
			}
		}
	}
	if track.width == 0 || track.height == 0 {
		track.width, track.height = 1280, 720
	}
	return track
}

func (c *composer) elapsed() int64 { return time.Since(c.start).Milliseconds() }
