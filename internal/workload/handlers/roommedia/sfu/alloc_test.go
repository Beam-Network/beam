package sfu

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type allocFixture struct {
	t       *testing.T
	conn    *subscriberConn
	video   *DownTrack
	camera  *Track
	mic     *Track
	logMu   sync.Mutex
	logs    []string
	now     time.Time
	targets []int
	rates   map[*Track][]int64
}

func newAllocFixture(t *testing.T) *allocFixture {
	t.Helper()
	f := &allocFixture{t: t, now: time.Unix(1_800_000_000, 0)}
	session, _ := testSession(t, mediacontracts.RoleSFU, time.Minute)
	session.opts.Logf = func(format string, args ...any) {
		f.logMu.Lock()
		defer f.logMu.Unlock()
		f.logs = append(f.logs, fmt.Sprintf(format, args...))
	}
	f.conn = &subscriberConn{id: "r_viewer", session: session}
	f.camera = &Track{session: session, kind: webrtc.RTPCodecTypeVideo, info: mediacontracts.Track{TrackID: "t_cam",
		ParticipantID: "p_speaker", Kind: "video", Source: "camera", Codec: "vp8"}}

	f.camera.Layer("q").temporal.Store(true)
	f.camera.Layer("h").temporal.Store(true)
	f.mic = &Track{session: session, kind: webrtc.RTPCodecTypeAudio, info: mediacontracts.Track{TrackID: "t_mic",
		ParticipantID: "p_speaker", Kind: "audio", Source: "microphone", Codec: "opus"}}
	f.mic.Layer("")
	audio := newDownTrack(f.conn, "slot-1", webrtc.RTPCodecTypeAudio)
	f.video = newDownTrack(f.conn, "slot-2", webrtc.RTPCodecTypeVideo)
	f.conn.slots = []*DownTrack{audio, f.video}
	audio.assign(f.mic, nil, noPrefs())
	f.video.assign(f.camera, nil, noPrefs())
	f.rates = map[*Track][]int64{f.camera: {120_000, 240_000}, f.mic: {35_000}}
	return f
}

func (f *allocFixture) addScreen() *DownTrack {
	screen := &Track{session: f.conn.session, kind: webrtc.RTPCodecTypeVideo, info: mediacontracts.Track{TrackID: "t_screen",
		ParticipantID: "p_speaker", Kind: "video", Source: "screen", Codec: "vp8"}}
	screen.Layer("")
	slot := newDownTrack(f.conn, "slot-3", webrtc.RTPCodecTypeVideo)
	f.conn.slots = append(f.conn.slots, slot)
	slot.assign(screen, nil, noPrefs())
	f.rates[screen] = []int64{300_000}
	return slot
}

func (f *allocFixture) addCamera(slotID string) *DownTrack {
	camera := &Track{session: f.conn.session, kind: webrtc.RTPCodecTypeVideo, info: mediacontracts.Track{TrackID: "t_cam_" + slotID,
		ParticipantID: "p_" + slotID, Kind: "video", Source: "camera", Codec: "vp8"}}
	camera.Layer("q").temporal.Store(true)
	camera.Layer("h").temporal.Store(true)
	slot := newDownTrack(f.conn, slotID, webrtc.RTPCodecTypeVideo)
	f.conn.slots = append(f.conn.slots, slot)
	slot.assign(camera, nil, noPrefs())
	f.rates[camera] = []int64{120_000, 240_000}
	return slot
}

func (f *allocFixture) feed() {
	for track, rates := range f.rates {
		for index, layer := range track.Layers() {
			if index >= len(rates) {
				continue
			}
			layer.received(f.now.UnixNano())
			layer.rate.mu.Lock()
			layer.rate.windowStart, layer.rate.bps = f.now.UnixNano(), rates[index]
			layer.rate.mu.Unlock()
		}
	}
}

func (f *allocFixture) run(estimate int64, d time.Duration) (spatial, temporal int) {
	f.t.Helper()
	f.conn.estimate.Store(estimate)
	for end := f.now.Add(d); f.now.Before(end); f.now = f.now.Add(allocationInterval) {
		f.feed()
		f.conn.allocateAt(f.now)
		spatial, temporal = f.target()
		f.targets = append(f.targets, spatial)
	}
	return spatial, temporal
}

func (f *allocFixture) target() (int, int) {
	f.video.mu.Lock()
	defer f.video.mu.Unlock()
	return f.video.target, f.video.targetTemporal
}

func (f *allocFixture) paused() bool {
	for _, target := range f.targets {
		if target < 0 {
			return true
		}
	}
	return false
}

func TestTransientEstimateDipKeepsTheLowestLayer(t *testing.T) {
	f := newAllocFixture(t)
	if spatial, _ := f.run(1_000_000, time.Second); spatial != 1 {
		t.Fatalf("1 Mbit/s: forwarding spatial layer %d, want 1 (320 px)", spatial)
	}
	f.targets = nil
	spatial, temporal := f.run(gccMinBitrate, 3*time.Second)
	if f.paused() {
		t.Fatalf("a 3 s dip to the GCC floor paused the video (targets %v)", f.targets)
	}
	if spatial != 0 || temporal != 0 {
		t.Fatalf("during the dip: s%dt%d, want the lowest layer at temporal layer 0", spatial, temporal)
	}

	f.targets = nil
	spatial, _ = f.run(400_000, upgradeAfter+allocationInterval)
	if spatial != 1 || f.paused() {
		t.Fatalf("after the dip: spatial %d (targets %v), want 1 without a pause", spatial, f.targets)
	}
}

func TestSustainedShortBudgetPausesThenResumes(t *testing.T) {
	f := newAllocFixture(t)
	f.run(1_000_000, time.Second)
	f.targets = nil
	f.run(gccMinBitrate, pauseAfter-allocationInterval)
	if f.paused() {
		t.Fatalf("paused before pauseAfter: %v", f.targets)
	}
	if spatial, _ := f.run(gccMinBitrate, 2*allocationInterval); spatial >= 0 {
		t.Fatalf("still forwarding spatial layer %d after %s short of the lowest layer", spatial, pauseAfter+allocationInterval)
	}
	if spatial, temporal := f.run(160_000, allocationInterval); spatial != 0 || temporal != 0 {
		t.Fatalf("estimate back at 160 kbit/s: s%dt%d, want an immediate resume at s0t0", spatial, temporal)
	}
	if !f.logged("layer event=pause") || !f.logged("layer event=resume") {
		t.Fatalf("pause and resume not logged: %v", f.logs)
	}
}

func TestUpgradeNeedsASteadyBudget(t *testing.T) {
	f := newAllocFixture(t)
	f.run(200_000, time.Second)
	f.targets = nil
	for range 6 {
		f.run(400_000, allocationInterval)
		f.run(200_000, allocationInterval)
	}
	for _, target := range f.targets {
		if target != 0 {
			t.Fatalf("flickering estimate switched layers: %v", f.targets)
		}
	}
}

func TestLayersThePublisherStartsLaterAreTakenAtOnce(t *testing.T) {
	f := newAllocFixture(t)
	f.camera.Layer("f").temporal.Store(true)
	layers := []int64{150_000, 500_000, 1_500_000}
	f.rates[f.camera] = layers[:1]
	if spatial, _ := f.run(5_000_000, time.Second); spatial != 0 {
		t.Fatalf("only the first layer flows: spatial %d, want 0", spatial)
	}
	for started := 2; started <= len(layers); started++ {
		f.rates[f.camera] = layers[:started]
		if spatial, _ := f.run(5_000_000, allocationInterval); spatial != started-1 {
			t.Fatalf("layer %d started with a budget that covers it: spatial %d at the next allocation, want %d",
				started-1, spatial, started-1)
		}
	}
	if !f.logged("reason=starting") {
		t.Fatalf("the upgrade to a starting layer is not logged with reason=starting: %v", f.logs)
	}

	f.run(5_000_000, upgradeAfter)
	if spatial, _ := f.run(300_000, 10*time.Second); spatial != 0 {
		t.Fatalf("300 kbit/s: spatial %d, want 0", spatial)
	}
	dwell := f.conn.allocStates[f.video].upgradeDwell()
	f.targets = nil
	if spatial, _ := f.run(5_000_000, 30*time.Second); spatial != 2 {
		t.Fatalf("5 Mbit/s again: spatial %d, want 2", spatial)
	}
	for index, target := range f.targets {
		if target > 0 {
			if waited := time.Duration(index) * allocationInterval; waited < dwell {
				t.Fatalf("upgraded %s after the estimate recovered, before the slot's %s dwell (targets %v)", waited, dwell, f.targets)
			}
			break
		}
	}
}

func (f *allocFixture) logged(fragment string) bool {
	f.logMu.Lock()
	defer f.logMu.Unlock()
	for _, line := range f.logs {
		if strings.Contains(line, fragment) {
			return true
		}
	}
	return false
}

func TestProbeAimsAtTheNextStep(t *testing.T) {
	f := newAllocFixture(t)
	probe := func() (bool, int64, time.Duration) {
		f.conn.probe.mu.Lock()
		defer f.conn.probe.mu.Unlock()
		return f.conn.probe.active, f.conn.probe.goal, f.conn.probe.backoff
	}
	f.run(1_000_000, time.Second)
	f.run(gccMinBitrate, time.Second)
	active, goal, _ := probe()

	needed := float64(35_000 + 60_000)
	if want := int64(math.Ceil(needed / budgetHeadroom)); !active || goal != want {
		t.Fatalf("held subscriber: probe active %t goal %d, want a probe for %d", active, goal, want)
	}
	if spatial, temporal := f.run(goal, allocationInterval); spatial != 0 || temporal != 0 {
		t.Fatalf("estimate at the probe goal: s%dt%d, want s0t0 kept by the budget", spatial, temporal)
	}
	if active, next, _ := probe(); !active || next <= goal {
		t.Fatalf("probe after reaching its goal: active %t goal %d, want the next step above %d", active, next, goal)
	}
	f.run(120_000, allocationInterval)
	f.run(100_000, allocationInterval)
	if active, _, backoff := probe(); active || backoff != probeBackoffMin {
		t.Fatalf("estimate fell during the probe: active %t backoff %s, want stopped for %s", active, backoff, probeBackoffMin)
	}
	f.run(100_000, probeBackoffMin+allocationInterval)
	if active, _, _ := probe(); !active {
		t.Fatal("no new probe after the backoff")
	}
	f.run(100_000, probeProgress)

	if active, _, backoff := probe(); active || backoff != probeBackoffMin {
		t.Fatalf("flat estimate: probe active %t backoff %s, want stopped for %s", active, backoff, probeBackoffMin)
	}
	if !f.logged("event=probe_failed_flat") || !f.logged("event=probe_start") {
		t.Fatalf("probe events not logged: %v", f.logs)
	}
}

func TestProbeBacksOffOnACappedLink(t *testing.T) {
	f := newAllocFixture(t)
	f.run(1_000_000, time.Second)
	f.run(gccMinBitrate, pauseAfter+allocationInterval)
	starts := 0
	var lastStart time.Time
	var gaps []time.Duration
	for range int(10 * time.Minute / allocationInterval) {
		f.conn.probe.mu.Lock()
		before := f.conn.probe.active
		f.conn.probe.mu.Unlock()
		f.run(gccMinBitrate, allocationInterval)
		f.conn.probe.mu.Lock()
		after := f.conn.probe.active
		f.conn.probe.mu.Unlock()
		if !before && after {
			if starts > 0 {
				gaps = append(gaps, f.now.Sub(lastStart))
			}
			starts++
			lastStart = f.now
		}
	}
	f.conn.probe.mu.Lock()
	backoff, failures := f.conn.probe.backoff, f.conn.probe.failures
	f.conn.probe.mu.Unlock()
	if backoff != probeBackoffMax {
		t.Fatalf("after 10 min of failed probes: backoff %s (%d failures), want %s", backoff, failures, probeBackoffMax)
	}

	if starts > 10 {
		t.Fatalf("%d probes in 10 minutes on a capped link (gaps %v)", starts, gaps)
	}
	for index := 1; index < len(gaps); index++ {
		if gaps[index] < gaps[index-1] {
			t.Fatalf("probe gaps shrink without a change: %v", gaps)
		}
	}

	f.run(gccMinBitrate*13/10, probeBackoffMin+allocationInterval)
	f.conn.probe.mu.Lock()
	active := f.conn.probe.active
	f.conn.probe.mu.Unlock()
	if !active {
		t.Fatal("no probe after the estimate grew on its own")
	}
}

func TestNodePaddingBudget(t *testing.T) {
	budget := newPaddingBudget(8_000_000, nil)
	now := time.Unix(1_800_000_000, 0)
	if got := budget.available(now); got != 100_000 {
		t.Fatalf("initial credit %d, want the 100 ms burst", got)
	}
	budget.spend(100_000)
	if got := budget.available(now); got != 0 {
		t.Fatalf("credit after spending it all: %d", got)
	}
	if got := budget.available(now.Add(20 * time.Millisecond)); got != 20_000 {
		t.Fatalf("credit 20 ms later: %d, want 20000", got)
	}
	var none *paddingBudget
	if int64(none.available(now)) < maxPaddingBPS {
		t.Fatal("no budget must not limit")
	}
	if maxPaddingBPS != maxPaddingBurst*paddingPacketBytes*8*int64(time.Second/probeTick) {
		t.Fatal("maxPaddingBPS is not what the per-tick packet cap carries")
	}
}

func TestProbesWaitForTheirWholeRate(t *testing.T) {
	cpu := 0.1
	budget := newPaddingBudget(2*maxPaddingBPS, func() float64 { return cpu })
	conns := make([]*subscriberConn, 3)
	for index := range conns {
		conns[index] = &subscriberConn{api: &SubscriberAPI{padding: budget}}
	}
	now := time.Unix(1_800_000_000, 0)
	start := func(c *subscriberConn) string {
		return c.probe.update(c, now, 1_000_000, 0, 5_000_000, 500_000)
	}
	if start(conns[0]) != "probe_start" || start(conns[1]) != "probe_start" {
		t.Fatal("two probes fit the budget")
	}
	if event := start(conns[2]); event != "" || conns[2].probe.failures != 0 {
		t.Fatalf("a third probe: event %q, %d failures; want it to wait", event, conns[2].probe.failures)
	}

	if event := conns[0].probe.update(conns[0], now, 5_000_000, 0, 0, 500_000); event != "probe_done" {
		t.Fatalf("event %q", event)
	}
	if event := start(conns[2]); event != "probe_start" {
		t.Fatalf("the waiting probe: %q", event)
	}

	if event := conns[1].probe.update(conns[1], now, 1_000_000, 0.5, 5_000_000, 500_000); event != "probe_failed_loss" {
		t.Fatalf("event %q", event)
	}
	if budget.reserved != maxPaddingBPS {
		t.Fatalf("%d bit/s reserved, want one probe's", budget.reserved)
	}

	cpu = 0.7
	if event := start(conns[0]); event != "" {
		t.Fatalf("a probe on a busy Worker: %q", event)
	}
	if budget.available(now) == 0 {
		t.Fatal("the probe under way keeps its padding")
	}
	cpu = 0.8
	if got := budget.available(now); got != 0 {
		t.Fatalf("%d bytes of padding on a saturated Worker", got)
	}
}

type recordingWriter struct {
	mu       sync.Mutex
	headers  []rtp.Header
	payloads [][]byte
}

func (w *recordingWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	copied := *header
	copied.Extensions = append([]rtp.Extension(nil), header.Extensions...)
	w.headers = append(w.headers, copied)
	w.payloads = append(w.payloads, append([]byte(nil), payload...))
	return header.MarshalSize() + len(payload), nil
}

func (f *allocFixture) forwardingSlot() (*recordingWriter, func(seq uint16, marker, keyframe bool, payload []byte, dd []byte)) {
	writer := &recordingWriter{}
	f.video.bindMu.Lock()
	f.video.bound, f.video.writer, f.video.ssrc = true, writer, 4242
	f.video.payloads = map[string]webrtc.PayloadType{"video/vp8": 96}
	f.video.bindMu.Unlock()
	f.video.setTarget(0, 2, "bandwidth")
	layer := f.camera.layerAt(0)
	source := NewSource(nil)
	return writer, func(seq uint16, marker, keyframe bool, payload []byte, dd []byte) {
		meta := &PacketMeta{Keyframe: keyframe, StartOfFrame: keyframe, Temporal: -1, AudioLevel: -1, Mime: "video/vp8", DD: dd}
		f.video.write(layer, source, &rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: uint32(seq/3) * 3000, Marker: marker},
			Payload: payload}, meta)
	}
}

func outputOf(t *testing.T, writer *recordingWriter, inputs []uint16) map[uint16]uint16 {
	t.Helper()
	seen := map[uint16]bool{}
	out := map[uint16]uint16{}
	media := 0
	for _, header := range writer.headers {
		if seen[header.SequenceNumber] {
			t.Fatalf("sequence number %d written twice: %+v", header.SequenceNumber, writer.headers)
		}
		seen[header.SequenceNumber] = true
		if !header.Padding && media < len(inputs) {
			out[inputs[media]] = header.SequenceNumber
			media++
		}
	}
	return out
}

func TestLatePacketAfterTwoPaddingPoints(t *testing.T) {
	f := newAllocFixture(t)
	writer, send := f.forwardingSlot()
	send(1000, false, true, nil, nil)
	send(1002, true, false, nil, nil)
	if f.video.pad(1) == 0 {
		t.Fatal("no padding after 1002")
	}
	send(1003, false, false, nil, nil)
	send(1004, true, false, nil, nil)
	if f.video.pad(1) == 0 {
		t.Fatal("no padding after 1004")
	}
	send(1001, false, false, nil, nil)
	send(1005, true, false, nil, nil)
	out := outputOf(t, writer, []uint16{1000, 1002, 1003, 1004, 1001, 1005})
	base := out[1000]
	want := map[uint16]uint16{1000: base, 1001: base + 1, 1002: base + 2, 1003: base + 4, 1004: base + 5, 1005: base + 7}
	for in, expected := range want {
		if out[in] != expected {
			t.Fatalf("input %d went out as %d, want %d (output %v)", in, out[in], expected, out)
		}
	}
}

func TestForwardedPacketsCarryTheirOwnExtensions(t *testing.T) {
	f := newAllocFixture(t)
	writer, send := f.forwardingSlot()
	f.video.bindMu.Lock()
	f.video.idDD = 5
	f.video.bindMu.Unlock()
	descriptor := []byte{0x80, 0x00, 0x01}
	send(1000, false, true, nil, descriptor)
	send(1001, true, false, nil, nil)
	if len(writer.headers) != 2 {
		t.Fatalf("%d packets written, want 2", len(writer.headers))
	}
	if got := writer.headers[0].GetExtension(5); string(got) != string(descriptor) {
		t.Fatalf("first packet: descriptor %x, want %x", got, descriptor)
	}
	if second := writer.headers[1]; second.Extension || len(second.Extensions) != 0 {
		t.Fatalf("second packet: extensions %+v", second.Extensions)
	}
}

func TestTooLatePacketIsDropped(t *testing.T) {
	f := newAllocFixture(t)
	writer, send := f.forwardingSlot()
	send(1000, true, true, nil, nil)
	seq := uint16(1002)
	for range padPointsKept + 1 {
		send(seq, true, false, nil, nil)
		if f.video.pad(1) == 0 {
			t.Fatalf("no padding after %d", seq)
		}
		seq++
	}
	written := len(writer.headers)
	send(1001, false, false, nil, nil)
	if len(writer.headers) != written {
		t.Fatalf("a packet older than the %d padding points kept was written: %+v", padPointsKept, writer.headers[written:])
	}
	outputOf(t, writer, nil)
}

func TestPaddingInAnE2EESession(t *testing.T) {
	f := newAllocFixture(t)
	f.video.bindMu.Lock()
	f.video.idDD = 5
	f.video.bindMu.Unlock()
	writer, send := f.forwardingSlot()
	frames := [][]byte{{0x10, 0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a, 0xa1, 0xb2, 0xc3}, {0x10, 0x01, 0xf0, 0x0d, 0xbe, 0xef}, {0x10, 0x01, 0x5f, 0x17}}
	descriptors := [][]byte{{0x80, 0x00, 0x01}, {0x80, 0x00, 0x02}, {0x80, 0x00, 0x03}}
	send(1000, true, true, frames[0], descriptors[0])
	if f.video.pad(2*paddingPacketBytes) == 0 {
		t.Fatal("no padding")
	}
	send(1001, true, false, frames[1], descriptors[1])
	send(1002, true, false, frames[2], descriptors[2])
	media := 0
	for index, header := range writer.headers {
		payload := writer.payloads[index]
		if header.Padding {
			if header.GetExtension(5) != nil {
				t.Fatalf("padding packet carries a dependency descriptor: %+v", header)
			}
			if len(payload) == 0 || int(payload[len(payload)-1]) != len(payload) {
				t.Fatalf("padding packet payload is not all padding: %d bytes, last %d", len(payload), payload[len(payload)-1])
			}
			continue
		}
		if string(payload) != string(frames[media]) {
			t.Fatalf("SFrame payload %d changed: %x, want %x", media, payload, frames[media])
		}
		if string(header.GetExtension(5)) != string(descriptors[media]) {
			t.Fatalf("descriptor %d changed: %x", media, header.GetExtension(5))
		}
		media++
	}
	if media != 3 || len(writer.headers) != 5 {
		t.Fatalf("%d media and %d packets, want 3 media and 2 padding", media, len(writer.headers))
	}
}

func (w *recordingWriter) Write(b []byte) (int, error) { return len(b), nil }

func TestPaddingKeepsTheSequence(t *testing.T) {
	f := newAllocFixture(t)
	writer := &recordingWriter{}
	f.video.bindMu.Lock()
	f.video.bound, f.video.writer, f.video.ssrc = true, writer, 4242
	f.video.payloads = map[string]webrtc.PayloadType{"video/vp8": 96}
	f.video.bindMu.Unlock()
	f.video.setTarget(0, 2, "bandwidth")
	layer := f.camera.layerAt(0)
	source := NewSource(nil)
	send := func(seq uint16, marker, keyframe bool) {
		f.video.write(layer, source, &rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: uint32(seq/3) * 3000, Marker: marker}},
			&PacketMeta{Keyframe: keyframe, StartOfFrame: keyframe, Temporal: -1, AudioLevel: -1, Mime: "video/vp8"})
	}
	send(1000, false, true)
	send(1002, true, false)
	if sent := f.video.pad(2 * paddingPacketBytes); sent == 0 {
		t.Fatal("no padding between frames")
	}
	send(1001, false, false)
	send(1003, false, false)
	if sent := f.video.pad(paddingPacketBytes); sent != 0 {
		t.Fatal("padding inside a frame")
	}
	send(1004, true, false)
	got := map[uint16]bool{}
	var padding int
	for _, header := range writer.headers {
		if got[header.SequenceNumber] {
			t.Fatalf("sequence number %d written twice: %+v", header.SequenceNumber, writer.headers)
		}
		got[header.SequenceNumber] = true
		if header.Padding {
			padding++
			if header.PayloadType != 96 || header.SSRC != 4242 || header.Marker {
				t.Fatalf("padding packet %+v", header)
			}
		}
	}
	first := writer.headers[0].SequenceNumber
	for seq := first; seq != first+uint16(len(writer.headers)); seq++ {
		if !got[seq] {
			t.Fatalf("gap at %d: %+v", seq, writer.headers)
		}
	}
	if padding != 2 {
		t.Fatalf("%d padding packets, want 2", padding)
	}

	if late := writer.headers[4]; late.Padding || late.SequenceNumber != first+1 {
		t.Fatalf("late packet written as %+v, want sequence %d", late, first+1)
	}
}

func targetOf(slot *DownTrack) (int, int) {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.target, slot.targetTemporal
}

func TestHoldStaysWithinItsBound(t *testing.T) {
	f := newAllocFixture(t)
	screen := f.addScreen()
	f.run(1_000_000, time.Second)
	if spatial, _ := targetOf(screen); spatial != 0 {
		t.Fatalf("screen share at 1 Mbit/s: spatial %d", spatial)
	}
	f.run(240_000, allocationInterval)
	if spatial, temporal := targetOf(screen); spatial != 0 || temporal != 2 {
		t.Fatalf("screen share during the dip: s%dt%d, want held whole (s0t2)", spatial, temporal)
	}
	if spatial, _ := f.target(); spatial >= 0 {
		t.Fatalf("camera during the dip: spatial %d, want paused (past %.1f times the estimate)", spatial, holdOverEstimate)
	}
}

func TestDipOfAStageViewerHoldsEveryCamera(t *testing.T) {
	f := newAllocFixture(t)
	second, third := f.addCamera("slot-3"), f.addCamera("slot-4")
	f.run(1_000_000, time.Second)
	f.run(150_000, allocationInterval)
	for name, slot := range map[string]*DownTrack{"first": f.video, "second": second, "third": third} {
		if spatial, _ := targetOf(slot); spatial < 0 {
			t.Fatalf("%s camera paused by a 150 kbit/s dip under a smoothed estimate near 1 Mbit/s", name)
		}
	}
	f.run(150_000, pauseAfter)
	if spatial, _ := f.target(); spatial < 0 {
		t.Fatalf("first camera paused at 150 kbit/s, where its temporal layer 0 fits the budget")
	}
	for name, slot := range map[string]*DownTrack{"second": second, "third": third} {
		if spatial, _ := targetOf(slot); spatial >= 0 {
			t.Fatalf("%s camera still forwarding spatial layer %d after %s short of its lowest layer", name, spatial, pauseAfter)
		}
	}
}

func TestNoHoldUnderLoss(t *testing.T) {
	f := newAllocFixture(t)
	f.run(1_000_000, time.Second)
	f.conn.loss.Store(math.Float64bits(0.2))
	if spatial, _ := f.run(gccMinBitrate, allocationInterval); spatial >= 0 {
		t.Fatalf("20 %% loss at the GCC floor: spatial %d, want paused at once", spatial)
	}
}

func TestNoHoldUnderSmoothedLoss(t *testing.T) {
	f := newAllocFixture(t)
	f.conn.loss.Store(math.Float64bits(0.05))
	f.run(1_000_000, time.Second)
	if spatial, _ := f.run(gccMinBitrate, allocationInterval); spatial >= 0 {
		t.Fatalf("5 %% loss (smoothed above %.0f %%) at the GCC floor: spatial %d, want paused at once", keepLoss*100, spatial)
	}
}

type fakeEstimator struct {
	target int
	loss   float64
}

func (e *fakeEstimator) AddStream(_ *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	return writer
}
func (e *fakeEstimator) WriteRTCP([]rtcp.Packet, interceptor.Attributes) error { return nil }
func (e *fakeEstimator) GetTargetBitrate() int                                 { return e.target }
func (e *fakeEstimator) OnTargetBitrateChange(func(int))                       {}
func (e *fakeEstimator) GetStats() map[string]any                              { return map[string]any{"averageLoss": e.loss} }
func (e *fakeEstimator) Close() error                                          { return nil }

func TestEstimatesStoredOutOfOrderAreIgnored(t *testing.T) {
	f := newAllocFixture(t)
	f.conn.api = &SubscriberAPI{estimator: &fakeEstimator{target: 1_000_000}}
	f.feed()
	f.conn.estimate.Store(gccMinBitrate)
	f.conn.allocateAt(f.now)
	if spatial, _ := f.target(); spatial != 1 {
		t.Fatalf("estimator at 1 Mbit/s, stale stored 100 kbit/s: spatial %d, want 1", spatial)
	}
	if got := f.conn.estimate.Load(); got != 1_000_000 {
		t.Fatalf("stored estimate %d, want the estimator's", got)
	}
	f.conn.api.estimator.(*fakeEstimator).loss = 0.3
	if loss := f.conn.currentLoss(); loss != 0.3 {
		t.Fatalf("loss %v, want the estimator's 0.3", loss)
	}
}
