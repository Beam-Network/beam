package record

import (
	"context"
	"strings"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

func (u *upstream) onTrack(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	mid := ""
	for _, transceiver := range u.pc.GetTransceivers() {
		if transceiver.Receiver() == receiver {
			mid = transceiver.Mid()
			break
		}
	}
	rid := remote.RID()
	go func() {

		buffer := make([]byte, 1500)
		for {
			var err error
			if rid != "" {
				_, _, err = receiver.ReadSimulcast(buffer, rid)
			} else {
				_, _, err = receiver.Read(buffer)
			}
			if err != nil {
				return
			}
		}
	}()
	video := false
	switch strings.ToLower(remote.Codec().MimeType) {
	case strings.ToLower(webrtc.MimeTypeVP8):
		video = true
	case strings.ToLower(webrtc.MimeTypeOpus):
	default:
		return
	}
	ssrc := uint32(remote.SSRC())
	var current *binding
	var builder *samplebuilder.SampleBuilder
	arrivals := map[uint32]time.Time{}
	var stream usage.Stream
	for {
		packet, attributes, err := remote.ReadRTP()
		if err != nil {
			return
		}
		if u.meter.Received(&stream, packet, attributes) {

			continue
		}
		u.env.IngressB.Add(int64(packet.MarshalSize()))
		u.mu.Lock()
		value := u.bindings[mid]
		u.mu.Unlock()
		if value == nil {
			continue
		}
		if value != current {
			current = value
			value.ssrc.Store(ssrc)
			if video {
				builder = samplebuilder.New(512, &codecs.VP8Packet{}, 90000)
			} else {
				builder = samplebuilder.New(64, &codecs.OpusPacket{}, 48000)
			}
			clear(arrivals)
		}
		now := time.Now()
		arrivals[packet.Timestamp] = now
		builder.Push(packet)
		for sample := builder.Pop(); sample != nil; sample = builder.Pop() {
			at, ok := arrivals[sample.PacketTimestamp]
			if !ok {
				at = now
			}
			delete(arrivals, sample.PacketTimestamp)
			if len(sample.Data) > 0 {
				u.onFrame(current, sample.Data, sample.PacketTimestamp, at, sample.PrevDroppedPackets > 0)
			}
		}
		if len(arrivals) > 1024 {
			for timestamp, at := range arrivals {
				if now.Sub(at) > 5*time.Second {
					delete(arrivals, timestamp)
				}
			}
		}
	}
}

func (u *upstream) onFrame(value *binding, data []byte, timestamp uint32, at time.Time, dropped bool) {
	record := mc.SFrameChunkRecord{AtUS: uint64(at.UnixMicro()), RTPTimestamp: timestamp, Frame: data}
	if value.kind == webrtc.RTPCodecTypeAudio {
		if dropped {
			record.Flags |= mc.SFrameChunkFlagDiscontinuity
		}
		u.writer.frame(value.trackID, record, value.fresh.Swap(false))
		return
	}
	u.mu.Lock()
	selector := u.selectors[value.trackID]
	u.mu.Unlock()
	if selector == nil {
		return
	}

	decision := selector.frame(value, data[0]&0x01 == 0, dropped, at)
	if decision.ask != nil {
		u.askKeyFrame(decision.ask)
	}
	if !decision.write {
		return
	}
	record.Layer, record.Flags = value.spatial, decision.flags
	u.writer.frame(value.trackID, record, decision.restart)
}

func (u *upstream) maintain(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.done:
			return
		case now := <-ticker.C:
			u.mu.Lock()
			selectors := make([]*selector, 0, len(u.selectors))
			for _, selector := range u.selectors {
				selectors = append(selectors, selector)
			}
			u.mu.Unlock()
			for _, selector := range selectors {
				if ask := selector.pending(now); ask != nil {
					u.askKeyFrame(ask)
				}
			}
		}
	}
}

func (u *upstream) askKeyFrame(value *binding) {
	ssrc := value.ssrc.Load()
	if ssrc == 0 {
		return
	}
	_ = u.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
}
