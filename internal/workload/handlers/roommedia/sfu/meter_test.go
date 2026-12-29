package sfu

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestMediaBytesAgreeAtBothEnds(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	h.feedback = true
	alice, bob := h.join("alice"), h.join("bob")
	waitFor(t, "media", 10*time.Second, func() bool { return alice.received.Load() > 20 && bob.received.Load() > 20 })
	subscriber := h.lookup("whep", bob.whep).(*subscriberConn)
	publisher := h.lookup("whip", alice.whip).(*publisherConn)
	now := func() int64 { return subscriber.usage.NowMS() }
	_, sent := subscriber.usage.Totals(now())
	received := bob.mediaBytes.Load()
	connected, _ := subscriber.usage.Totals(now())
	_, published := publisher.usage.Totals(now())
	started := time.Now()
	time.Sleep(4 * time.Second)
	laterConnected, laterSent := subscriber.usage.Totals(now())
	laterReceived := bob.mediaBytes.Load()
	_, laterPublished := publisher.usage.Totals(now())
	elapsed := time.Since(started).Milliseconds()
	check := func(what string, got, want int64) {
		t.Helper()
		if diff := max(got-want, want-got); want == 0 || diff*50 > want {
			t.Fatalf("%s: %d, truth %d", what, got, want)
		}
	}
	check("bytes sent", laterSent-sent, laterReceived-received)
	check("connected time", laterConnected-connected, elapsed)

	if diff := (laterPublished - published) - (laterReceived - received); max(diff, -diff)*4 > laterReceived-received {
		t.Fatalf("published %d, received %d", laterPublished-published, laterReceived-received)
	}
	if class := subscriber.mediaClass(started); class != mediacontracts.ClassSD && class != mediacontracts.ClassHD {
		t.Fatalf("class %q of a camera", class)
	}
	if class := publisher.mediaClass(time.Now().Add(time.Minute)); class != "" {
		t.Fatalf("class %q without media", class)
	}

	bob.gate.dead.Store(true)
	waitFor(t, "ICE to notice", 15*time.Second, func() bool {
		return subscriber.pc.ICEConnectionState() != webrtc.ICEConnectionStateConnected
	})
	time.Sleep(50 * time.Millisecond)
	before, _ := subscriber.usage.Totals(now())
	time.Sleep(500 * time.Millisecond)
	if after, _ := subscriber.usage.Totals(now()); after != before {
		t.Fatalf("%d ms more while ICE is lost", after-before)
	}
}

func TestPacketBytes(t *testing.T) {
	packet := &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: 65_530, CSRC: []uint32{1, 2}}, Payload: make([]byte, 100)}
	_ = packet.SetExtension(1, []byte{1, 2, 3})
	raw, _ := packet.Marshal()
	var stream usage.Stream
	check := func(name string, packet *rtp.Packet, attributes interceptor.Attributes, raw []byte, kind string, repeat bool) {
		t.Helper()
		media, overhead, ok := mediacontracts.RTPPacketBytes(raw, kind, repeat)
		got, waste, again := stream.PacketBytes(packet, attributes)
		if !ok || int64(got) != media || int64(waste) != overhead {
			t.Fatalf("%s: %d %d, contract %d %d", name, got, waste, media, overhead)
		}
		if want := repeat || kind == "rtx"; again != want {
			t.Fatalf("%s: repeat %t, want %t", name, again, want)
		}
	}
	repaired := interceptor.Attributes{webrtc.AttributeRtxSsrc: uint32(7)}

	rtx := func(raw []byte) []byte {
		return append(append(append([]byte{}, raw[:len(raw)-100]...), 0, 1), raw[len(raw)-100:]...)
	}
	check("media", packet, nil, raw, "media", false)
	check("the same again", packet, nil, raw, "media", true)
	check("its RTX copy", packet, repaired, rtx(raw), "rtx", false)
	for step := range 20 {
		packet.SequenceNumber += uint16(1 + step%3)
		raw, _ = packet.Marshal()
		check("recovered through RTX", packet, repaired, rtx(raw), "rtx_recovered", false)
		check("its late original", packet, nil, raw, "media", true)
	}
	stale := &rtp.Packet{Header: packet.Header, Payload: packet.Payload}
	stale.SequenceNumber -= 9_000
	staleRaw, _ := stale.Marshal()
	check("older than the window", stale, nil, staleRaw, "media", true)
	padded := append(append([]byte{}, raw...), 0, 0, 0, 4)
	padded[0] |= 0x20
	padded[3]++
	var received rtp.Packet
	if err := received.Unmarshal(padded); err != nil {
		t.Fatal(err)
	}
	check("padded", &received, nil, padded, "media", false)
	probe := &rtp.Packet{Header: rtp.Header{Version: 2, Padding: true, PaddingSize: 200, SequenceNumber: packet.SequenceNumber + 9}}
	raw, _ = probe.Marshal()
	var onlyPadding rtp.Packet
	if err := onlyPadding.Unmarshal(raw); err != nil {
		t.Fatal(err)
	}
	check("probe", &onlyPadding, nil, raw, "media", false)
}

func TestRepeatsAreNotForwarded(t *testing.T) {
	f := newAllocFixture(t)
	writer, _ := f.forwardingSlot()
	conn := &publisherConn{session: f.conn.session}
	layer := f.camera.layerAt(0)
	source := NewSource(nil)
	var stream usage.Stream
	copied := interceptor.Attributes{webrtc.AttributeRtxSsrc: uint32(7)}
	key := []byte{0x10, 0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a, 0x40, 0x01, 0xf0, 0x00}
	inter := []byte{0x10, 0x01, 0xbe, 0xef}
	fed := 0
	send := func(seq uint16, payload []byte, attributes interceptor.Attributes, first bool) {
		packet := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: seq, Timestamp: uint32(seq) * 3000,
			Marker: true}, Payload: payload}
		if first {
			fed += packet.MarshalSize()
		}
		conn.receive(&stream, layer, source, packet, attributes, ExtensionIDs{}, "video/vp8")
	}
	send(100, key, nil, true)
	send(102, inter, nil, true)
	for range 50 {
		send(100, key, copied, false)
		send(102, inter, copied, false)
	}
	send(102, inter, nil, false)
	send(101, inter, copied, true)
	send(101, inter, copied, false)
	send(103, inter, nil, true)
	var written []uint16
	for _, header := range writer.headers {
		written = append(written, header.SequenceNumber)
	}
	if want := []uint16{100, 102, 101, 103}; !slices.Equal(written, want) {
		t.Fatalf("forwarded %v, want %v", written, want)
	}
	layer.rate.mu.Lock()
	counted := layer.rate.windowBytes
	layer.rate.mu.Unlock()
	if counted != int64(fed) {
		t.Fatalf("the layer's rate counts %d bytes, want %d", counted, fed)
	}
}

func TestMeteredSizeIsNotTheAllocators(t *testing.T) {
	track := &Track{kind: webrtc.RTPCodecTypeVideo}
	layer := track.Layer("")
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc6, 0x58}
	layer.inspect(&rtp.Packet{Payload: append([]byte{24, 0, byte(len(sps))}, sps...)}, ExtensionIDs{}, "video/h264")
	if layer.width.Load() != 0 || layer.height.Load() != 0 {
		t.Fatal("the allocator's size changed")
	}
	if width, height := track.size(layer); mediacontracts.VideoClass(width, height) != mediacontracts.ClassFHD {
		t.Fatal(width, height)
	}
}

func TestOutageStopsSending(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	v2 := true
	reporter, err := usage.New(usage.Config{WorkloadID: "w1", SessionID: "msn_test", NodeID: "sfu-1", WorkerID: "worker-1", Role: mediacontracts.RoleSFU,
		Features: func() (bool, bool) { return v2, false }}, h.key)
	if err != nil {
		t.Fatal(err)
	}
	h.session.opts.Usage = reporter
	alice, bob := h.join("alice"), h.join("bob")
	waitFor(t, "media", 10*time.Second, func() bool { return alice.received.Load() > 20 && bob.received.Load() > 20 })
	subscriber := h.lookup("whep", bob.whep).(*subscriberConn)
	subscriber.followOutage(false)
	waitFor(t, "sending to stop", outageSendLimit+3*time.Second, subscriber.suspended.Load)
	time.Sleep(200 * time.Millisecond)
	before := bob.video.Load()
	time.Sleep(time.Second)
	if bob.video.Load() != before {
		t.Fatal("media sent after the outage limit")
	}
	subscriber.followOutage(true)
	waitFor(t, "video to resume", 10*time.Second, func() bool { return bob.video.Load() > before+20 })

	v2 = false
	subscriber.followOutage(false)
	if subscriber.outage != nil {
		t.Fatal("an outage timer without v2")
	}
}

func TestLayerSize(t *testing.T) {
	track := &Track{info: mediacontracts.Track{Layers: []mediacontracts.SimulcastLayer{{RID: "q"}, {RID: "h"}, {RID: "f"}}}}
	q, h, f := track.Layer("q"), track.Layer("h"), track.Layer("f")
	if width, _ := track.size(q); width != 0 {
		t.Fatal("a size out of nothing")
	}
	f.width.Store(1920)
	f.height.Store(1080)
	for layer, want := range map[*Layer]int64{q: 270, h: 540, f: 1080} {
		if _, height := track.size(layer); height != want {
			t.Fatalf("%s: %d, want %d", layer.rid, height, want)
		}
	}
	track.info.Layers[1].Width, track.info.Layers[1].Height = 1280, 720
	if width, height := track.size(h); mediacontracts.VideoClass(width, height) != mediacontracts.ClassHD {
		t.Fatal(width, height)
	}
	h.width.Store(360)
	h.height.Store(640)
	if width, height := track.size(h); mediacontracts.VideoClass(width, height) != mediacontracts.ClassSD {
		t.Fatal(width, height)
	}
}

func BenchmarkMeters(b *testing.B) {
	key, _ := usage.NewKey()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-1", SessionID: "msn_test", NodeID: "sfu-1", WorkerID: "worker-1", Role: mediacontracts.RoleSFU}, key)
	if err != nil {
		b.Fatal(err)
	}
	connection := reporter.Open(usage.ConnectionInfo{Direction: usage.DirectionEgress, Transport: usage.TransportWHEP})
	var wire atomic.Int64
	writer := (&wireCounter{total: &wire}).BindLocalStream(nil, interceptor.RTPWriterFunc(
		func(*rtp.Header, []byte, interceptor.Attributes) (int, error) { return 1, nil }))
	header, payload := &rtp.Header{Version: 2}, make([]byte, 1000)
	b.ReportAllocs()
	for b.Loop() {
		written, _ := writer.Write(header, payload, nil)
		connection.AddRTP(written, header.MarshalSize()+len(payload), 0)
	}
}

func TestForwardedClassIsTheMostDemandingLayerOfTheSample(t *testing.T) {
	track := &Track{info: mediacontracts.Track{Layers: []mediacontracts.SimulcastLayer{{RID: "q"}, {RID: "h"}, {RID: "f"}}}}
	track.Layer("q")
	h, f := track.Layer("h"), track.Layer("f")
	f.width.Store(1920)
	f.height.Store(1080)
	slot := &DownTrack{kind: webrtc.RTPCodecTypeVideo, track: track}
	sample := time.Now().UnixNano()

	slot.current = f.spatial
	slot.noteForwarded(sample + int64(100*time.Millisecond))
	slot.current = h.spatial
	slot.noteForwarded(sample + int64(900*time.Millisecond))
	slot.lastForward = sample + int64(900*time.Millisecond)
	if got := slot.forwarded(sample); got != mediacontracts.ClassFHD {
		t.Fatalf("the sample of the switch: %q, want fhd", got)
	}
	if got := slot.forwarded(sample + int64(500*time.Millisecond)); got != mediacontracts.ClassSD {
		t.Fatalf("after the switch: %q, want sd", got)
	}
	if got := slot.forwarded(sample + int64(time.Second)); got != "" {
		t.Fatalf("nothing forwarded since: %q", got)
	}

	slot.track, slot.current = nil, -1
	if got := slot.forwarded(sample); got != mediacontracts.ClassFHD {
		t.Fatalf("a slot without track: %q, want fhd", got)
	}

	other := &Track{info: mediacontracts.Track{Layers: []mediacontracts.SimulcastLayer{{RID: "q"}}}}
	q := other.Layer("q")
	q.width.Store(640)
	q.height.Store(360)
	slot.track, slot.current = other, q.spatial
	slot.noteForwarded(sample + int64(950*time.Millisecond))
	slot.lastForward = sample + int64(950*time.Millisecond)
	if got := slot.forwarded(sample); got != mediacontracts.ClassFHD {
		t.Fatalf("after a change of track: %q, want fhd", got)
	}
	if got := slot.forwarded(sample + int64(920*time.Millisecond)); got != mediacontracts.ClassSD {
		t.Fatalf("the new track alone: %q, want sd", got)
	}
}
