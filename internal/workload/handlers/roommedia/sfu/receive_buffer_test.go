package sfu

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/transport/v4/packetio"
	"github.com/pion/webrtc/v4"
)

func freshBufferAt(clock *time.Time, limit int) *freshBuffer {
	buffer := packetio.NewBuffer()
	buffer.SetLimitSize(limit)
	return &freshBuffer{buffer: buffer, maxAge: maxReceiveAge, now: func() time.Time { return *clock }}
}

func TestFreshBufferDropsPacketsThatWaitedTooLong(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	buffer := freshBufferAt(&clock, receiveBufferBytes)
	for _, packet := range []struct {
		at      time.Duration
		payload string
	}{{0, "stale"}, {900 * time.Millisecond, "late"}, {1200 * time.Millisecond, "current"}} {
		at := clock
		clock = clock.Add(packet.at)
		if n, err := buffer.Write([]byte(packet.payload)); err != nil || n != len(packet.payload) {
			t.Fatalf("write %q: %d, %v", packet.payload, n, err)
		}
		clock = at
	}
	clock = clock.Add(1500 * time.Millisecond)
	read := make([]byte, 64)
	for _, want := range []string{"late", "current"} {
		n, err := buffer.Read(read)
		if err != nil || string(read[:n]) != want {
			t.Fatalf("read %q, %v; want %q", read[:n], err, want)
		}
	}
	if err := buffer.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := buffer.Read(read); err == nil {
		t.Fatalf("read %q from an empty buffer", read[:n])
	}
}

func TestFreshBufferRefusesAPacketWhenFull(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	buffer := freshBufferAt(&clock, 100)
	if _, err := buffer.Write(bytes.Repeat([]byte{1}, 60)); err != nil {
		t.Fatal(err)
	}
	if _, err := buffer.Write(bytes.Repeat([]byte{2}, 60)); !errors.Is(err, packetio.ErrFull) {
		t.Fatalf("second write: %v, want packetio.ErrFull", err)
	}
	read := make([]byte, 64)
	if n, err := buffer.Read(read); err != nil || !bytes.Equal(read[:n], bytes.Repeat([]byte{1}, 60)) {
		t.Fatalf("read %v, %v", read[:n], err)
	}
}

func TestFreshBufferShortReadAndClose(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	buffer := freshBufferAt(&clock, receiveBufferBytes)
	if _, err := buffer.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	short := make([]byte, 3)
	if n, err := buffer.Read(short); !errors.Is(err, io.ErrShortBuffer) || string(short[:n]) != "abc" {
		t.Fatalf("short read %q, %v", short[:n], err)
	}
	if err := buffer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := buffer.Read(make([]byte, 64)); !errors.Is(err, io.EOF) {
		t.Fatalf("read after close: %v, want io.EOF", err)
	}
}

func TestReceiveBuffersByPacketType(t *testing.T) {
	if _, ok := receiveBuffers(packetio.RTPBufferPacket, 1).(*freshBuffer); !ok {
		t.Fatal("an RTP stream has no freshBuffer")
	}
	if _, ok := receiveBuffers(packetio.RTCPBufferPacket, 1).(*packetio.Buffer); !ok {
		t.Fatal("an RTCP stream has no plain buffer")
	}
}

func TestFeedPassesAVideoSlotOnlyTheLayersItReads(t *testing.T) {
	f := newAllocFixture(t)
	writer, _ := f.forwardingSlot()
	q, h := f.camera.layerAt(0), f.camera.layerAt(1)
	source := NewSource(nil)
	keyframe := []byte{0x10, 0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a, 0x40, 0x01, 0xf0, 0x00}
	sequence := map[*Layer]uint16{}
	feed := func(layer *Layer) {
		sequence[layer]++
		layer.Feed(source, &rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: sequence[layer],
			Timestamp: uint32(sequence[layer]) * 3000}, Payload: keyframe}, ExtensionIDs{}, "video/vp8")
	}
	reads := func(want ...bool) {
		t.Helper()
		for index, layer := range []*Layer{q, h} {
			if got := f.video.reads(layer); got != want[index] {
				t.Fatalf("slot reads layer %d: %t, want %t", layer.spatial, got, want[index])
			}
		}
	}
	reads(true, false)
	feed(q)
	feed(h)
	if len(writer.headers) != 1 {
		t.Fatalf("%d packets written while forwarding q, want the q packet only", len(writer.headers))
	}
	f.video.setTarget(1, 2, "bandwidth")
	reads(true, true)
	feed(h)
	reads(false, true)
	feed(q)
	if len(writer.headers) != 2 {
		t.Fatalf("%d packets written after the switch to h, want 2", len(writer.headers))
	}
	f.video.setTarget(-1, -1, "budget")
	reads(false, false)
	audio := f.conn.slots[0]
	if !audio.reads(f.mic.Layer("")) {
		t.Fatal("an audio slot skips its track's packets")
	}
	if audio.kind != webrtc.RTPCodecTypeAudio {
		t.Fatal("the fixture's first slot is not audio")
	}
}
