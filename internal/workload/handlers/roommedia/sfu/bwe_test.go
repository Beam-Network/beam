package sfu

import (
	"bytes"
	"errors"
	"math"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/sfu/gcc"
)

type shaper struct {
	net.PacketConn
	limit atomic.Int64
	stall atomic.Int64
	in    chan shaped
}

type shaped struct {
	data    []byte
	addr    net.Addr
	release time.Time
}

const shaperQueue = 200 * time.Millisecond

func newShaper(conn net.PacketConn) *shaper {
	s := &shaper{PacketConn: conn, in: make(chan shaped, 8192)}
	go s.pump()
	return s
}

func (s *shaper) pump() {
	defer close(s.in)
	buf := make([]byte, 2048)
	var next, nextStall, stalled time.Time
	random := rand.New(rand.NewPCG(4, 2026))
	for {
		n, addr, err := s.PacketConn.ReadFrom(buf)
		if err != nil {
			return
		}
		now := time.Now()
		release := now
		if stall := s.stall.Load(); stall > 0 {
			if !now.Before(nextStall) {
				stalled = now.Add(time.Duration(random.Int64N(stall)))
				nextStall = now.Add(50*time.Millisecond + time.Duration(random.Int64N(int64(200*time.Millisecond))))
			}
			if stalled.After(release) {
				release = stalled
			}
		}
		if limit := s.limit.Load(); limit > 0 {
			if next.After(now) {
				release = next
			}
			if release.Sub(now) > shaperQueue {
				continue
			}
			release = release.Add(time.Duration(int64(n) * 8 * int64(time.Second) / limit))
			next = release
		}
		s.in <- shaped{data: append([]byte(nil), buf[:n]...), addr: addr, release: release}
	}
}

func (s *shaper) ReadFrom(p []byte) (int, net.Addr, error) {
	item, ok := <-s.in
	if !ok {
		return 0, nil, net.ErrClosed
	}
	if wait := time.Until(item.release); wait > 0 {
		time.Sleep(wait)
	}
	return copy(p, item.data), item.addr, nil
}

func TestVideoResumesAfterADownlinkDip(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end bandwidth test")
	}
	h := newRTCHarness(t, 30*time.Second)
	h.feedback = true
	start := time.Now()
	h.session.opts.Logf = func(format string, args ...any) {
		t.Logf("%6.1fs "+format, append([]any{time.Since(start).Seconds()}, args...)...)
	}
	a := h.join("guest-a")
	var link *shaper
	h.shape = func(conn net.PacketConn) net.PacketConn {
		link = newShaper(conn)
		return link
	}
	b := h.join("guest-b")
	h.shape = nil
	t.Cleanup(func() {
		for _, c := range []*rtcClient{a, b} {
			close(c.stop)
			_ = c.pub.Close()
			_ = c.sub.Close()
		}
	})
	waitFor(t, "both participants", 10*time.Second, func() bool { return h.participants() == 2 })
	conn, ok := h.lookup("whep", b.whep).(*subscriberConn)
	if !ok {
		t.Fatal("no WHEP connection for guest-b")
	}
	var slot *DownTrack
	target := func() (int, int) {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		return slot.target, slot.targetTemporal
	}
	waitFor(t, "a video slot for guest-b", 10*time.Second, func() bool {
		for _, candidate := range conn.slotsSnapshot() {
			if candidate.kind == webrtc.RTPCodecTypeVideo && candidate.assigned() != nil {
				slot = candidate
				return true
			}
		}
		return false
	})
	waitFor(t, "video to guest-b", 15*time.Second, func() bool {
		spatial, temporal := target()
		return b.video.Load() > 100 && spatial == 0 && temporal == 2
	})
	trace := func(what string) {
		spatial, temporal := target()
		padding, probing := conn.probe.snapshot()
		t.Logf("%s: estimate %d bit/s, target s%dt%d, video %d, padding packets %d (%d bytes, probing %t)", what,
			conn.estimate.Load(), spatial, temporal, b.video.Load(), b.padding.Load(), padding, probing)
	}
	trace("before the dip")

	link.limit.Store(80_000)
	paused := false
	for end := time.Now().Add(pauseAfter + 3*time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if spatial, _ := target(); spatial < 0 {
			paused = true
		}
	}
	trace("end of the dip")
	link.limit.Store(0)
	if !paused {
		t.Fatalf("an 80 kbit/s downlink for %s never paused the video (estimate %d)", pauseAfter+3*time.Second, conn.estimate.Load())
	}

	lifted := time.Now()
	before := b.video.Load()

	waitFor(t, "video to resume", 60*time.Second, func() bool {
		spatial, _ := target()
		return spatial >= 0 && b.video.Load() > before+50
	})
	trace("resumed")
	t.Logf("video resumed %s after the link came back", time.Since(lifted).Round(100*time.Millisecond))
	if b.padding.Load() == 0 {
		t.Fatal("the node resumed without probing: no padding reached the subscriber")
	}
	waitFor(t, "every temporal layer again", 10*time.Second, func() bool {
		_, temporal := target()
		return temporal == 2
	})
	trace("full layer")
	t.Logf("full layer %s after the link came back", time.Since(lifted).Round(100*time.Millisecond))
}

func TestRetransmissionsLeaveThroughThePacer(t *testing.T) {
	const media, rtx = 1111, 2222
	var written []uint32
	writer := interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
		written = append(written, header.SSRC)
		return len(payload), nil
	})
	api := &SubscriberAPI{pacer: newRepairPacer()}
	api.pacer.AddStream(media, writer)
	api.repairStream(rtx, media)
	for _, ssrc := range []uint32{media, rtx} {
		if _, err := api.pacer.Write(&rtp.Header{SSRC: ssrc}, []byte{1}, nil); err != nil {
			t.Fatalf("SSRC %d: %v", ssrc, err)
		}
	}
	if len(written) != 2 || written[1] != rtx {
		t.Fatalf("written %v, want the media packet then the RTX one", written)
	}
	if _, err := api.pacer.Write(&rtp.Header{SSRC: 3333}, []byte{1}, nil); !errors.Is(err, gcc.ErrUnknownStream) {
		t.Fatalf("unknown SSRC: %v", err)
	}

	api.forgetStream(rtx, media)
	if len(api.pacer.writers) != 0 || len(api.pacer.repair) != 0 {
		t.Fatalf("pacer maps after unbind: %d writers, %d RTX aliases", len(api.pacer.writers), len(api.pacer.repair))
	}
}

func TestRepeatedNACKsAreLimited(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	limiter := newNACKLimiter()
	limiter.now = func() time.Time { return now }
	limiter.BindLocalStream(&interceptor.StreamInfo{SSRC: 42}, nil)
	request := func(seqs ...uint16) []uint16 {
		nack := &rtcp.TransportLayerNack{MediaSSRC: 42, Nacks: rtcp.NackPairsFromSequenceNumbers(seqs)}
		limiter.filter(nack)
		var kept []uint16
		for _, pair := range nack.Nacks {
			kept = append(kept, pair.PacketList()...)
		}
		return kept
	}
	if kept := request(100, 101, 102); len(kept) != 3 {
		t.Fatalf("first request: %v", kept)
	}
	now = now.Add(nackResendDefault / 2)
	if kept := request(100, 101, 103); len(kept) != 1 || kept[0] != 103 {
		t.Fatalf("repeat inside the interval: %v, want only the new packet 103", kept)
	}
	for range nackMaxResends - 1 {
		now = now.Add(nackResendDefault)
		if kept := request(100); len(kept) != 1 {
			t.Fatalf("repeat after the interval: %v", kept)
		}
	}
	now = now.Add(nackResendDefault)
	if kept := request(100); len(kept) != 0 {
		t.Fatalf("packet resent more than %d times: %v", nackMaxResends, kept)
	}

	if kept := request(100 + nackHistory); len(kept) != 1 {
		t.Fatalf("newer packet in a reused slot: %v", kept)
	}

	limiter.setRTT(300 * time.Millisecond)
	if got := limiter.interval(); got != 300*time.Millisecond {
		t.Fatalf("interval with a 300 ms RTT: %s", got)
	}
	request(200)
	now = now.Add(200 * time.Millisecond)
	if kept := request(200); len(kept) != 0 {
		t.Fatalf("resent within the RTT: %v", kept)
	}
	now = now.Add(150 * time.Millisecond)
	if kept := request(200); len(kept) != 1 {
		t.Fatalf("not resent after the RTT: %v", kept)
	}
	limiter.setRTT(time.Millisecond)
	if got := limiter.interval(); got != nackResendFloor {
		t.Fatalf("interval with a 1 ms RTT: %s, want the floor %s", got, nackResendFloor)
	}
}

func TestNACKsForUnknownSSRCsAllocateNothing(t *testing.T) {
	limiter := newNACKLimiter()
	limiter.BindLocalStream(&interceptor.StreamInfo{SSRC: 7}, nil)
	for ssrc := uint32(1_000); ssrc < 21_000; ssrc++ {
		nack := &rtcp.TransportLayerNack{MediaSSRC: ssrc, Nacks: rtcp.NackPairsFromSequenceNumbers([]uint16{1, 2, 3})}
		limiter.filter(nack)
		if len(nack.Nacks) != 0 {
			t.Fatalf("NACK for unknown SSRC %d kept: %v", ssrc, nack.Nacks)
		}
	}
	if len(limiter.streams) != 1 {
		t.Fatalf("%d histories after NACKs for 20,000 unknown SSRCs, want 1", len(limiter.streams))
	}
	nack := &rtcp.TransportLayerNack{MediaSSRC: 7, Nacks: rtcp.NackPairsFromSequenceNumbers([]uint16{5})}
	if limiter.filter(nack); len(nack.Nacks) != 1 {
		t.Fatal("NACK for the connection's stream dropped")
	}
	limiter.UnbindLocalStream(&interceptor.StreamInfo{SSRC: 7})
	if len(limiter.streams) != 0 {
		t.Fatal("history kept after unbind")
	}
}

func TestSubscriberChainRetransmitsOnceAndReportsMediaOnly(t *testing.T) {
	const media, rtx, twccID = 1111, 2222, 5
	engine, err := mediaEngine(false)
	if err != nil {
		t.Fatal(err)
	}
	registry, api, err := subscriberInterceptors(engine)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := registry.Build("pc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	var mu sync.Mutex
	var sent []rtp.Header
	var reports []*rtcp.SenderReport
	chain.BindRTCPWriter(interceptor.RTCPWriterFunc(func(packets []rtcp.Packet, _ interceptor.Attributes) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		for _, packet := range packets {
			if report, ok := packet.(*rtcp.SenderReport); ok {
				reports = append(reports, report)
			}
		}
		return 0, nil
	}))
	info := &interceptor.StreamInfo{ID: "slot-1", SSRC: media, SSRCRetransmission: rtx, PayloadType: 96, PayloadTypeRetransmission: 97,
		ClockRate: 90_000, MimeType: webrtc.MimeTypeVP8, RTCPFeedback: []interceptor.RTCPFeedback{{Type: "nack"}},
		RTPHeaderExtensions: []interceptor.RTPHeaderExtension{{URI: "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01", ID: twccID}}}
	writer := chain.BindLocalStream(info, interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		copied := *header
		copied.Extensions = append([]rtp.Extension(nil), header.Extensions...)
		sent = append(sent, copied)
		return header.MarshalSize() + len(payload), nil
	}))
	api.repairStream(rtx, media)
	for seq := uint16(100); seq < 110; seq++ {
		if _, err := writer.Write(&rtp.Header{Version: 2, SSRC: media, PayloadType: 96, SequenceNumber: seq, Timestamp: 3000 * uint32(seq),
			Marker: true}, bytes.Repeat([]byte{0x42}, 100), nil); err != nil {
			t.Fatal(err)
		}
	}
	nack, _ := (&rtcp.TransportLayerNack{SenderSSRC: 1, MediaSSRC: media, Nacks: rtcp.NackPairsFromSequenceNumbers([]uint16{105})}).Marshal()
	reader := chain.BindRTCPReader(interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		return copy(b, nack), a, nil
	}))
	buffer := make([]byte, 1500)
	for range 3 {
		if _, _, err := reader.Read(buffer, nil); err != nil {
			t.Fatal(err)
		}
	}
	retransmissions := func() int {
		mu.Lock()
		defer mu.Unlock()
		count := 0
		for _, header := range sent {
			if header.SSRC == rtx {
				count++
			}
		}
		return count
	}
	waitFor(t, "the retransmission", 2*time.Second, func() bool { return retransmissions() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := retransmissions(); got != 1 {
		t.Fatalf("%d retransmissions of packet 105 asked for three times within the RTT, want 1", got)
	}
	mu.Lock()
	var twcc []uint16
	for _, header := range sent {
		var extension rtp.TransportCCExtension
		if err := extension.Unmarshal(header.GetExtension(twccID)); err != nil {
			mu.Unlock()
			t.Fatalf("packet without a transport-wide sequence number: %+v", header)
		}
		twcc = append(twcc, extension.TransportSequence)
	}
	mu.Unlock()
	for index := 1; index < len(twcc); index++ {
		if twcc[index] != twcc[index-1]+1 {
			t.Fatalf("transport-wide sequence numbers %v: a stamped packet never left (GCC counts it lost)", twcc)
		}
	}
	waitFor(t, "a sender report", 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	for _, report := range reports {
		if report.SSRC != media {
			t.Fatalf("sender report for SSRC %d, want the media's only", report.SSRC)
		}
		if report.PacketCount != 10 || report.OctetCount != 1000 {
			t.Fatalf("sender report counts %d packets, %d octets: want the 10 media packets (1000 octets), no RTX", report.PacketCount, report.OctetCount)
		}
	}
}

func TestLoadedReceiverDoesNotFlapLayers(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end bandwidth test")
	}
	h := newRTCHarness(t, 30*time.Second)
	h.feedback, h.simulcast = true, true
	start := time.Now()
	h.session.opts.Logf = func(format string, args ...any) {
		t.Logf("%6.1fs "+format, append([]any{time.Since(start).Seconds()}, args...)...)
	}
	a := h.join("guest-a")
	var link *shaper
	h.shape = func(conn net.PacketConn) net.PacketConn {
		link = newShaper(conn)
		return link
	}
	b := h.join("guest-b")
	h.shape = nil
	t.Cleanup(func() {
		for _, c := range []*rtcClient{a, b} {
			close(c.stop)
			_ = c.pub.Close()
			_ = c.sub.Close()
		}
	})
	waitFor(t, "both participants", 10*time.Second, func() bool { return h.participants() == 2 })
	conn, ok := h.lookup("whep", b.whep).(*subscriberConn)
	if !ok {
		t.Fatal("no WHEP connection for guest-b")
	}
	var slot *DownTrack
	waitFor(t, "a video slot for guest-b", 10*time.Second, func() bool {
		for _, candidate := range conn.slotsSnapshot() {
			if candidate.kind == webrtc.RTPCodecTypeVideo && candidate.assigned() != nil {
				slot = candidate
				return true
			}
		}
		return false
	})
	target := func() int {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		return slot.target
	}
	waitFor(t, "the high layer to guest-b", 20*time.Second, func() bool { return target() == 1 && b.video.Load() > 100 })

	link.stall.Store(int64(70 * time.Millisecond))
	requests := a.keyframeRequests.Load()
	video := b.video.Load()

	reason := func() string {
		conn.allocMu.Lock()
		defer conn.allocMu.Unlock()
		if state := conn.allocStates[slot]; state != nil {
			return state.reason
		}
		return ""
	}
	switches, returns, lossReturns, previous := 0, 0, 0, target()
	afterLoss := false
	low, high := int64(math.MaxInt64), int64(0)
	const measured = 60 * time.Second
	lastTrace := time.Now()
	for end := time.Now().Add(measured); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if current := target(); current != previous {
			switches++
			switch {
			case current < previous:
				afterLoss = afterLoss || reason() == "loss"
			case current == 1 && afterLoss:
				lossReturns++
				afterLoss = false
			case current == 1:
				returns++
			}
			previous = current
		}
		estimate := conn.estimate.Load()
		low, high = min(low, estimate), max(high, estimate)
		if estimator := conn.api.Estimator(); estimator != nil && time.Since(lastTrace) >= 5*time.Second {
			lastTrace = time.Now()
			stats := estimator.GetStats()
			t.Logf("estimate %d bit/s (delay %v, loss %v), GCC %v, average loss %.3f, target s%d", estimate, stats["delayTargetBitrate"],
				stats["lossTargetBitrate"], stats["state"], stats["averageLoss"], previous)
		}
	}
	link.stall.Store(0)
	requests = a.keyframeRequests.Load() - requests
	t.Logf("%s on a loaded receiver: %d layer switches (%d returns to the high layer, %d more after a loss downgrade), %d keyframe requests at the publisher, estimate %d-%d bit/s, %d video packets",
		measured, switches, returns, lossReturns, requests, low, high, b.video.Load()-video)
	if b.video.Load()-video < 1500 {
		t.Fatalf("video stalled on the loaded receiver: %d packets in %s", b.video.Load()-video, measured)
	}

	if returns > 1 {
		t.Fatalf("%d returns to the high layer (%d switches, %d returns after a loss downgrade) in %s on a loaded receiver (estimate %d-%d bit/s), want the layer kept",
			returns, switches, lossReturns, measured, low, high)
	}
}
