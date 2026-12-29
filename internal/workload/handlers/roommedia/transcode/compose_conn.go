package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

func (c *composer) connect(ctx context.Context, whep string) error {
	engine := &webrtc.MediaEngine{}
	for _, codec := range []webrtc.RTPCodecParameters{
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000,
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}, PayloadType: 96},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: 90000, SDPFmtpLine: "profile-id=0",
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}, PayloadType: 98},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}}, PayloadType: 102},
	} {
		if err := engine.RegisterCodec(codec, webrtc.RTPCodecTypeVideo); err != nil {
			return err
		}
	}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"},
		PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return err
	}
	registry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(engine, registry); err != nil {
		return err
	}
	settings := webrtc.SettingEngine{}
	config := c.role.env.Config
	if config.PublicIP != "" {
		if err := settings.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{External: []string{config.PublicIP},
			AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteReplace}); err != nil {
			return err
		}
	}
	if config.UDPPortMin != 0 {
		if err := settings.SetEphemeralUDPPortRange(config.UDPPortMin, config.UDPPortMax); err != nil {
			return err
		}
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(engine), webrtc.WithInterceptorRegistry(registry), webrtc.WithSettingEngine(settings))
	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: c.iceServers(ctx, whep)})
	if err != nil {
		return err
	}
	c.pc = pc
	c.meter.FollowICE(pc, nil)
	recvonly := webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}
	if c.hasVideo {
		for range videoSlots {
			if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, recvonly); err != nil {
				return err
			}
		}
	}
	for range c.slotCount {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, recvonly); err != nil {
			return err
		}
	}
	ordered := true
	channel, err := pc.CreateDataChannel(mc.EventsChannelLabel, &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		return err
	}
	c.events = channel
	channel.OnMessage(func(message webrtc.DataChannelMessage) { c.onEvent(message.Data) })
	channel.OnClose(func() { c.failWith(errors.New("event channel closed")) })
	pc.OnTrack(c.onTrack)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			c.failWith(errors.New("sfu connection " + state.String()))
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return err
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		return ctx.Err()
	}
	c.mu.Lock()
	for _, transceiver := range pc.GetTransceivers() {
		mid := transceiver.Mid()
		if transceiver.Kind() == webrtc.RTPCodecTypeVideo {
			c.video = append(c.video, newVideoSlot(mid))
			continue
		}
		c.audioMIDs = append(c.audioMIDs, mid)
		c.slots[mid] = newAudioSlot(uint64(audioTrackBase + len(c.audioMIDs) - 1))
	}
	c.mu.Unlock()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, whep, strings.NewReader(pc.LocalDescription().SDP))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/sdp")
	request.Header.Set("Authorization", "Bearer "+c.role.node.ServiceToken())
	response, err := broadcast.UpstreamClient(config, c.parent.TLSCertificateSHA256).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
		return fmt.Errorf("sfu WHEP: HTTP %d: %s", response.StatusCode, bytes.TrimSpace(answer))
	}
	return pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(answer)})
}

func (c *composer) iceServers(ctx context.Context, whep string) []webrtc.ICEServer {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(whep, "/whep")+"/ice", nil)
	if err != nil {
		return nil
	}
	request.Header.Set("Authorization", "Bearer "+c.role.node.ServiceToken())
	response, err := broadcast.UpstreamClient(c.role.env.Config, c.parent.TLSCertificateSHA256).Do(request)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	var ice mc.ICEResponse
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&ice) != nil {
		return nil
	}
	var servers []webrtc.ICEServer
	for _, server := range ice.ICEServers {
		entry := webrtc.ICEServer{URLs: server.URLs}
		if server.Username != nil && server.Credential != nil {
			entry.Username, entry.Credential = *server.Username, *server.Credential
		}
		servers = append(servers, entry)
	}
	return servers
}

func (c *composer) command(value any) {
	encoded, err := mc.MarshalWire(value)
	if err == nil && c.events != nil {
		_ = c.events.SendText(string(encoded))
	}
}

func (c *composer) nextID() string {
	c.commandID++
	return "c" + strconv.Itoa(c.commandID)
}

func (c *composer) onEvent(data []byte) {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &head) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch head.Type {
	case "welcome":
		var event mc.WelcomeEvent
		if json.Unmarshal(data, &event) == nil {
			c.addSnapshot(event.Participants, event.Tracks)
		}
	case "snapshot":
		var event mc.SnapshotEvent
		if json.Unmarshal(data, &event) == nil {
			c.addSnapshot(event.Participants, event.Tracks)
		}
	case "participant_joined", "participant_updated":
		var event mc.ParticipantEvent
		if json.Unmarshal(data, &event) == nil {
			c.participants[event.Participant.ParticipantID] = event.Participant
		}
	case "participant_left":
		var event mc.ParticipantLeftEvent
		if json.Unmarshal(data, &event) == nil {
			delete(c.participants, event.ParticipantID)
			delete(c.spoke, event.ParticipantID)
			for id, track := range c.tracks {
				if track.ParticipantID == event.ParticipantID {
					delete(c.tracks, id)
				}
			}
		}
	case "track_published":
		var event mc.TrackPublishedEvent
		if json.Unmarshal(data, &event) == nil {
			c.tracks[event.Track.TrackID] = event.Track
			c.logTrack("published", event.Track)
		}
	case "track_unpublished":
		var event mc.TrackUnpublishedEvent
		if json.Unmarshal(data, &event) == nil {
			c.logTrack("unpublished", c.tracks[event.TrackID])
			delete(c.tracks, event.TrackID)
		}
	case "track_muted":
		var event mc.TrackMutedEvent
		if json.Unmarshal(data, &event) == nil {
			if track, ok := c.tracks[event.TrackID]; ok {
				track.Muted = event.Muted
				c.tracks[event.TrackID] = track
				c.logTrack("muted", track)
			}
		}
	case "active_speakers":
		var event mc.ActiveSpeakersEvent
		if json.Unmarshal(data, &event) == nil {
			now := c.elapsed()
			for _, speaker := range event.Speakers {
				c.spoke[speaker.ParticipantID] = now
			}
			if event.DominantID != nil {
				c.spoke[*event.DominantID] = now
			}
		}
	case "migrate", "connection_closed", "kicked":
		go c.failWith(errors.New("sfu asked the transcoder to reconnect (" + head.Type + ")"))
		return
	default:
		return
	}
	c.reselect()
}

func (c *composer) addSnapshot(participants []mc.Participant, tracks []mc.Track) {
	for _, participant := range participants {
		c.participants[participant.ParticipantID] = participant
	}
	for _, track := range tracks {
		c.tracks[track.TrackID] = track
	}
	c.welcome.Do(func() { close(c.welcomed) })
}

func (c *composer) logTrack(change string, track mc.Track) {
	if track.Kind != "video" {
		return
	}
	log.Printf("media transcode %s: %s %s track %s of %s %s (muted %v)", c.nodeID(), track.Codec, track.Source,
		track.TrackID, track.ParticipantID, change, track.Muted)
}

func (c *composer) reselect() {
	c.bindFeeds(c.wantedFeeds())

	bound := map[string]string{}
	for mid, trackID := range c.audioBinding {
		if _, ok := c.tracks[trackID]; ok {
			bound[trackID] = mid
			continue
		}
		delete(c.audioBinding, mid)
		c.command(mc.UnsubscribeCommand{CommandHeader: mc.CommandHeader{Type: "unsubscribe", ID: c.nextID()}, TrackID: trackID})
	}
	var audio []string
	for id, track := range c.tracks {
		if track.Kind == "audio" && track.Codec == "opus" {
			if _, ok := bound[id]; !ok {
				audio = append(audio, id)
			}
		}
	}
	sort.Strings(audio)
	if total := len(bound) + len(audio); total > c.slotCount && c.slotCount < maxAudioSlots {

		c.role.composeSlots = min(maxAudioSlots, (total+minAudioSlots-1)/minAudioSlots*minAudioSlots)
		go c.failWith(fmt.Errorf("%d audio tracks: restarting the composition with %d slots", total, c.role.composeSlots))
	}
	for _, trackID := range audio {
		for _, mid := range c.audioMIDs {
			if _, used := c.audioBinding[mid]; used {
				continue
			}
			slotMID := mid
			c.audioBinding[mid] = trackID
			c.command(mc.SubscribeCommand{CommandHeader: mc.CommandHeader{Type: "subscribe", ID: c.nextID()},
				TrackID: trackID, MID: &slotMID})
			break
		}
	}
}

func (c *composer) onTrack(remote *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	mid := ""
	for _, transceiver := range c.pc.GetTransceivers() {
		if transceiver.Receiver() == receiver {
			mid = transceiver.Mid()
		}
	}
	go drainReceiver(receiver)
	if remote.Kind() == webrtc.RTPCodecTypeVideo {
		c.mu.Lock()
		var video *videoSlot
		for _, slot := range c.video {
			if slot.mid == mid {
				video, slot.ssrc = slot, remote.SSRC()
			}
		}
		c.mu.Unlock()
		if video != nil {
			c.readVideo(video, remote)
		}
		return
	}
	c.mu.Lock()
	slot := c.slots[mid]
	c.mu.Unlock()
	if slot == nil {
		return
	}
	var stream usage.Stream
	for {
		packet, attributes, err := remote.ReadRTP()
		if err != nil {
			return
		}
		if c.meter.Received(&stream, packet, attributes) || len(packet.Payload) == 0 {
			continue
		}
		c.mu.Lock()
		_, bound := c.audioBinding[mid]
		c.mu.Unlock()
		if !bound {
			continue
		}
		slot.push(packet.Timestamp, c.elapsed(), packet.Payload)
	}
}

func vp9KeyFrame(data []byte) bool {
	if len(data) == 0 || data[0]>>6 != 2 {
		return false
	}
	profile := int(data[0]>>5&1) | int(data[0]>>4&1)<<1
	bit := 4
	if profile == 3 {
		bit++
	}
	if data[0]>>(7-bit)&1 == 1 {
		return false
	}
	bit++
	return data[0]>>(7-bit)&1 == 0
}

func drainReceiver(receiver *webrtc.RTPReceiver) {
	buffer := make([]byte, 1500)
	for {
		if _, _, err := receiver.Read(buffer); err != nil {
			return
		}
	}
}

type meteredWriter struct {
	w     io.Writer
	usage *broadcast.Connection
	total interface{ Add(int64) int64 }
}

func (m *meteredWriter) Write(p []byte) (int, error) {
	n, err := m.w.Write(p)
	m.usage.AddV1(n)
	m.total.Add(int64(n))
	return n, err
}
