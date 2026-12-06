package transcode

import (
	"slices"
	"sort"
	"sync"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/opus"
)

const (
	clockWindowS   = 5
	clockJumpMS    = 2000
	playoutDelayMS = 200
	audioBufferMS  = 2000
)

var opusSilence = []byte{0xf8, 0xff, 0xfe}

type mediaClock struct {
	rate     int64
	anchored bool
	last     uint32
	ticks    int64
	anchor   int64
	window   [clockWindowS]delayBucket
}

type delayBucket struct {
	second int64
	least  int64
	set    bool
}

func newMediaClock(rate int64) mediaClock { return mediaClock{rate: rate} }

func (m *mediaClock) media(ts uint32) int64 {
	return (m.ticks + int64(int32(ts-m.last))) * 1000 / m.rate
}

func (m *mediaClock) note(ts uint32, arrival int64) {
	if m.anchored {
		if delay := arrival - m.media(ts); delay < m.anchor-clockJumpMS || delay > m.anchor+clockJumpMS {
			m.anchored = false
		}
	}
	if !m.anchored {
		m.last, m.ticks, m.window = ts, 0, [clockWindowS]delayBucket{}
	}
	delay := arrival - m.media(ts)
	if step := int64(int32(ts - m.last)); step > 0 {
		m.ticks += step
		m.last = ts
	}
	second := max(arrival, 0) / 1000
	bucket := &m.window[second%clockWindowS]
	if !bucket.set || bucket.second != second {
		*bucket = delayBucket{second: second, least: delay, set: true}
	} else if delay < bucket.least {
		bucket.least = delay
	}
	m.anchor, m.anchored = delay, true
	for _, other := range m.window {
		if other.set && other.second > second-clockWindowS && other.least < m.anchor {
			m.anchor = other.least
		}
	}
}

func (m *mediaClock) time(ts uint32) int64 { return m.media(ts) + m.anchor }

type mediaBlock struct {
	track uint64
	at    int64
	key   bool
	data  []byte
}

type audioSlot struct {
	number uint64
	mu     sync.Mutex
	clock  mediaClock
	queue  []audioPacket
	next   int64
}

type audioPacket struct {
	at       int64
	duration int64
	data     []byte
}

func newAudioSlot(number uint64) *audioSlot {
	return &audioSlot{number: number, clock: newMediaClock(48000)}
}

func (s *audioSlot) push(ts uint32, arrival int64, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock.note(ts, arrival)
	packet := audioPacket{at: s.clock.time(ts), duration: opusFrameDuration(payload), data: append([]byte(nil), payload...)}
	position := sort.Search(len(s.queue), func(i int) bool { return s.queue[i].at > packet.at })
	s.queue = slices.Insert(s.queue, position, packet)
	for len(s.queue) > 1 && s.queue[len(s.queue)-1].at-s.queue[0].at > audioBufferMS {
		s.queue = s.queue[1:]
	}
}

func (s *audioSlot) begin(start int64) {
	s.mu.Lock()
	s.next = start
	s.mu.Unlock()
}

func (s *audioSlot) fill(horizon int64) []mediaBlock {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []mediaBlock
	for s.next <= horizon {
		for len(s.queue) > 0 && s.queue[0].at < s.next-s.queue[0].duration/2 {
			s.queue = s.queue[1:]
		}
		data, duration := opusSilence, int64(opusFrameMS)
		if len(s.queue) > 0 && s.queue[0].at < s.next+s.queue[0].duration/2 {
			data, duration = s.queue[0].data, s.queue[0].duration
			s.queue = s.queue[1:]
		}
		out = append(out, mediaBlock{track: s.number, at: s.next, key: true, data: data})
		s.next += duration
	}
	return out
}

func opusFrameDuration(packet []byte) int64 {
	if duration := opus.PacketDuration2(packet) / 48; duration > 0 {
		return duration
	}
	return opusFrameMS
}
