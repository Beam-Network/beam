package sfu

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

func botSession(t *testing.T) (*Session, *[]any) {
	t.Helper()
	factory, err := NewAPIFactory(Network{})
	if err != nil {
		t.Fatal(err)
	}
	var reported []any
	session, err := NewSession(Options{SessionID: "msn_bots", NodeID: "sfu-1", Role: mediacontracts.RoleSFU, Factory: factory,
		SessionEvent: func(body any) { reported = append(reported, body) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		session.Close()
		_ = factory.Close()
	})
	return session, &reported
}

func joinLocked(session *Session, identity, role, kind string) *Participant {
	claims := mediacontracts.TokenClaims{Identity: identity, Role: role, Nonce: "nonce-" + identity, Expires: time.Now().Add(time.Hour).Unix()}
	if kind != "" {
		claims.Kind = &kind
	}
	participant, _ := session.participantLocked(claims)
	session.grantLocked(participant, claims)
	return participant
}

func TestOpusFmtpPerSource(t *testing.T) {
	if got := mediacontracts.OpusFmtpFor(mediacontracts.TrackSourceMusic); got != "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1" {
		t.Fatalf("music fmtp = %q", got)
	}
	for _, source := range []string{"microphone", "screen_audio", "custom"} {
		if got := mediacontracts.OpusFmtpFor(source); got != opusFmtp {
			t.Fatalf("%s fmtp = %q, want the voice fmtp %q", source, got, opusFmtp)
		}
	}
	if pt := opusPayloadType("111 opus/48000/2"); pt != 111 {
		t.Fatalf("opus payload type = %d", pt)
	}
	if pt := opusPayloadType("63 red/48000/2"); pt != 0 {
		t.Fatalf("red read as opus: %d", pt)
	}
}

func TestWHIPAnswersMusicInStereo(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for range 2 {
		if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio,
			webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	offeredVoice := fmtpOf(t, offer.SDP, "0")
	request, _ := http.NewRequest(http.MethodPost, h.server.URL+"/v1/rtc/msn_test/whip", strings.NewReader(offer.SDP))
	request.Header.Set("Authorization", "Bearer "+h.token("dj"))
	request.Header.Set("Content-Type", "application/sdp")
	request.Header.Set(mediacontracts.TrackSourcesHeader, "0=microphone,1=music")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("whip: %d %s", response.StatusCode, body)
	}
	if got := fmtpOf(t, string(body), "1"); got != mediacontracts.OpusFmtpMusic {
		t.Fatalf("music section fmtp = %q, want %q", got, mediacontracts.OpusFmtpMusic)
	}
	if got := fmtpOf(t, string(body), "0"); got != offeredVoice || strings.Contains(got, "stereo") {
		t.Fatalf("microphone section fmtp = %q, want the offered %q", got, offeredVoice)
	}
	h.session.mu.RLock()
	sources := map[string]bool{}
	for _, track := range h.session.tracks {
		sources[track.info.Source] = true
	}
	h.session.mu.RUnlock()
	if !sources["music"] || !sources["microphone"] {
		t.Fatalf("published sources = %v", sources)
	}
}

func TestWHIPRefusesMusicVideo(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodPost, h.server.URL+"/v1/rtc/msn_test/whip", strings.NewReader(offer.SDP))
	request.Header.Set("Authorization", "Bearer "+h.token("vj"))
	request.Header.Set("Content-Type", "application/sdp")
	request.Header.Set(mediacontracts.TrackSourcesHeader, "0=music")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_request") {
		t.Fatalf("music video: %d %s", response.StatusCode, body)
	}
}

func fmtpOf(t *testing.T, raw, mid string) string {
	t.Helper()
	var description sdp.SessionDescription
	if err := description.UnmarshalString(raw); err != nil {
		t.Fatal(err)
	}
	for _, media := range description.MediaDescriptions {
		if value, _ := media.Attribute("mid"); value != mid {
			continue
		}
		pt := ""
		for _, attribute := range media.Attributes {
			if attribute.Key == "rtpmap" && opusPayloadType(attribute.Value) != 0 {
				pt, _, _ = strings.Cut(attribute.Value, " ")
			}
		}
		for _, attribute := range media.Attributes {
			if attribute.Key == "fmtp" && strings.HasPrefix(attribute.Value, pt+" ") {
				return strings.TrimPrefix(attribute.Value, pt+" ")
			}
		}
		return ""
	}
	t.Fatalf("no media section %s", mid)
	return ""
}

func TestMusicIsNeverAnActiveSpeaker(t *testing.T) {
	session, _ := botSession(t)
	now := time.Now()
	add := func(id, participant, source string, level int) {
		track := &Track{session: session, kind: webrtc.RTPCodecTypeAudio, info: mediacontracts.Track{TrackID: id,
			ParticipantID: participant, Kind: "audio", Source: source, Codec: "opus", Layers: []mediacontracts.SimulcastLayer{}}}
		for offset := 0; offset < 10; offset++ {
			track.level.observe(now.Add(-time.Duration(offset)*20*time.Millisecond), level, true)
		}
		session.tracks[id] = track
	}
	session.mu.Lock()
	add("t_music", "p_bot", mediacontracts.TrackSourceMusic, 10)
	add("t_voice", "p_human", "microphone", 40)
	tracks := session.speechTracksLocked()
	session.mu.Unlock()
	if len(tracks) != 1 || tracks[0].info.TrackID != "t_voice" {
		t.Fatalf("speech tracks = %v", tracks)
	}
	var detector speakerDetector
	speakers, dominant, _ := detector.update(now, tracks)
	if len(speakers) != 1 || speakers[0].TrackID != "t_voice" || dominant == nil || *dominant != "p_human" {
		t.Fatalf("speakers = %+v dominant = %v", speakers, dominant)
	}
}

func TestKindFromTokenIsCarried(t *testing.T) {
	session, reported := botSession(t)
	session.mu.Lock()
	bot := joinLocked(session, "notetaker", mediacontracts.RoleSubscribe, mediacontracts.KindBot)
	human := joinLocked(session, "alice", mediacontracts.RoleSubscribe, "")
	participants, _ := session.snapshotLocked()
	session.mu.Unlock()
	if bot.info.Kind != mediacontracts.KindBot || human.info.Kind != "" {
		t.Fatalf("kinds = %q, %q", bot.info.Kind, human.info.Kind)
	}

	if !bot.announced || human.announced || len(participants) != 1 || participants[0].Identity != "notetaker" {
		t.Fatalf("announced bot=%t human=%t snapshot=%+v", bot.announced, human.announced, participants)
	}
	encoded, err := newEvent(mediacontracts.ParticipantEvent{EventHeader: header("participant_joined"), Participant: bot.info})
	if err != nil {
		t.Fatal(err)
	}
	var event struct {
		Participant map[string]json.RawMessage `json:"participant"`
	}
	if err := json.Unmarshal(encoded.template, &event); err != nil {
		t.Fatal(err)
	}

	if _, present := event.Participant["activities"]; string(event.Participant["kind"]) != `"bot"` || present {
		t.Fatalf("participant object = %s", encoded.template)
	}
	human.info.Activities = []string{"translating"}
	encoded, _ = newEvent(mediacontracts.ParticipantEvent{EventHeader: header("participant_updated"), Participant: human.info})
	if strings.Contains(string(encoded.template), `"kind"`) || !strings.Contains(string(encoded.template), `"activities":["translating"]`) {
		t.Fatalf("human participant object = %s", encoded.template)
	}
	kinds := map[string]string{}
	for _, body := range *reported {
		if joined, ok := body.(*mediacontracts.ParticipantJoinedBody); ok {
			kinds[joined.Identity] = joined.ParticipantKind
			raw, _ := mediacontracts.MarshalWire(joined)
			if _, err := mediacontracts.DecodeSessionEventBody(raw); err != nil {
				t.Fatalf("participant_joined %s: %v", raw, err)
			}
			if joined.Identity == "alice" && strings.Contains(string(raw), "participant_kind") {
				t.Fatalf("a human's participant_joined changed shape: %s", raw)
			}
		}
	}
	if kinds["notetaker"] != mediacontracts.KindBot || kinds["alice"] != "" {
		t.Fatalf("participant_joined kinds = %v", kinds)
	}
}

func TestSetActivitiesRules(t *testing.T) {
	session, reported := botSession(t)
	session.mu.Lock()
	bot := joinLocked(session, "recorder", mediacontracts.RolePublish, mediacontracts.KindBot)
	human := joinLocked(session, "alice", mediacontracts.RoleSubscribe, "")
	session.mu.Unlock()
	botConn := &subscriberConn{session: session, participant: bot}
	humanConn := &subscriberConn{session: session, participant: human}

	command := func(activities ...string) mediacontracts.SetActivitiesCommand {
		return mediacontracts.SetActivitiesCommand{CommandHeader: mediacontracts.CommandHeader{Type: "set_activities", ID: "c1"},
			Activities: activities}
	}

	later := func(participant *Participant) { participant.activitiesAt = participant.activitiesAt.Add(-time.Second) }
	if err := botConn.setActivities(command("transcribing", "recording")); err != nil {
		t.Fatalf("bot: %v", err)
	}
	if got := strings.Join(bot.info.Activities, ","); got != "transcribing,recording" {
		t.Fatalf("bot activities = %s", got)
	}

	if err := botConn.setActivities(command("assisting")); err == nil || err.Code != "rate_limited" {
		t.Fatalf("second command within a second: %v", err)
	}
	later(bot)
	if err := botConn.setActivities(command("transcribing", "recording")); err != nil {
		t.Fatalf("unchanged set: %v", err)
	}
	if err := botConn.setActivities(command("transcribing", "recording")); err == nil || err.Code != "rate_limited" {
		t.Fatalf("an unchanged set counts as accepted: %v", err)
	}
	later(bot)

	if err := botConn.setActivities(command("assisting")); err != nil || strings.Join(bot.info.Activities, ",") != "assisting" {
		t.Fatalf("replace: %v %v", err, bot.info.Activities)
	}
	if err := humanConn.setActivities(command("recording")); err == nil || err.Code != "forbidden" {
		t.Fatalf("human recording: %v", err)
	}
	if err := humanConn.setActivities(command("transcribing")); err == nil || err.Code != "forbidden" {
		t.Fatalf("human transcribing: %v", err)
	}
	if human.announced || len(human.info.Activities) != 0 {
		t.Fatal("a refused set changed the participant")
	}

	if err := humanConn.setActivities(command("translating")); err != nil || !human.announced {
		t.Fatalf("human translating: %v announced=%t", err, human.announced)
	}
	for _, refused := range [][]string{{"recording", "recording"}, {"filming"}, {"recording", "transcribing", "translating", "assisting", "recording"}, nil} {
		if err := botConn.setActivities(command(refused...)); err == nil || err.Code != "invalid_command" {
			t.Fatalf("%v: %v", refused, err)
		}
	}
	clear := command()
	clear.Activities = []string{}
	later(bot)
	if err := botConn.setActivities(clear); err != nil || len(bot.info.Activities) != 0 {
		t.Fatalf("clear: %v %v", err, bot.info.Activities)
	}
	var updates []string
	for _, body := range *reported {
		if updated, ok := body.(*mediacontracts.ParticipantUpdatedBody); ok {
			updates = append(updates, updated.Identity+":"+updated.ParticipantKind+":"+strings.Join(updated.Activities, "+"))
			raw, _ := mediacontracts.MarshalWire(updated)
			if _, err := mediacontracts.DecodeSessionEventBody(raw); err != nil {
				t.Fatalf("participant_updated %s: %v", raw, err)
			}
		}
	}
	want := "recorder:bot:transcribing+recording|recorder:bot:assisting|alice::translating|recorder:bot:"
	if got := strings.Join(updates, "|"); got != want {
		t.Fatalf("participant_updated reports = %s, want %s", got, want)
	}
}

func TestBotAsksThirtyTwoAudioSlots(t *testing.T) {

	audio := func(count int) []offerSection {
		list := []offerSection{{kind: "application"}}
		for range count {
			list = append(list, offerSection{kind: "audio"})
		}
		return list
	}
	if mediaSections(audio(32)) > slotLimit(false) || mediaSections(audio(33)) <= slotLimit(false) {
		t.Fatalf("32 audio slots allowed, 33 refused: limit %d", slotLimit(false))
	}
}

func TestRelayRefusesSetActivities(t *testing.T) {
	factory, err := NewAPIFactory(Network{})
	if err != nil {
		t.Fatal(err)
	}
	session, err := NewSession(Options{SessionID: "msn_relay", NodeID: "relay-weur-1", Role: mediacontracts.RoleRelay, Factory: factory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close(); _ = factory.Close() })
	session.mu.Lock()
	listener := joinLocked(session, "alice", mediacontracts.RoleSubscribe, "")
	session.mu.Unlock()
	refused := (&subscriberConn{session: session, participant: listener}).setActivities(mediacontracts.SetActivitiesCommand{
		CommandHeader: mediacontracts.CommandHeader{Type: "set_activities", ID: "c1"}, Activities: []string{"translating"}})
	if refused == nil || refused.Code != "forbidden" || !strings.Contains(refused.Detail, "relay-weur-1") {
		t.Fatalf("relay set_activities: %v", refused)
	}
}

func TestRelayMirrorsKindAndActivities(t *testing.T) {
	session, _ := botSession(t)
	info := mediacontracts.Participant{ParticipantID: "p_bot", Identity: "notetaker", Role: "subscribe", Kind: mediacontracts.KindBot}
	session.UpsertRemoteParticipant(info)
	info.Activities = []string{"transcribing"}
	session.UpsertRemoteParticipant(info)
	session.mu.RLock()
	mirrored := session.participants["p_bot"].info
	session.mu.RUnlock()
	if mirrored.Kind != mediacontracts.KindBot || strings.Join(mirrored.Activities, ",") != "transcribing" {
		t.Fatalf("mirrored = %+v", mirrored)
	}

	session.UpsertRemoteParticipant(mediacontracts.Participant{ParticipantID: "p_h", Identity: "carol", Role: "publish",
		Kind: mediacontracts.KindHuman})

	var event mediacontracts.ParticipantEvent
	if err := json.Unmarshal([]byte(`{"type":"participant_joined","seq":1,"ts_ms":1,"participant":{"participant_id":"p_old",
		"identity":"bob","name":null,"role":"publish","meta":null,"joined_at_ms":1}}`), &event); err != nil {
		t.Fatal(err)
	}
	session.UpsertRemoteParticipant(event.Participant)
	session.mu.RLock()
	old := session.participants["p_old"].info
	session.mu.RUnlock()
	if old.Kind != "" || len(old.Activities) != 0 || session.participants["p_h"].info.Kind != "" {
		t.Fatalf("old parent participant = %+v", old)
	}
}

func whepWithEvents(t *testing.T, h *rtcHarness, token string, opening ...string) (string, chan string) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	settings := webrtc.SettingEngine{}
	settings.SetICEUDPMux(webrtc.NewICEUDPMux(nil, conn))
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	engine := &webrtc.MediaEngine{}
	_ = engine.RegisterDefaultCodecs()
	client, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	events, err := client.CreateDataChannel(mediacontracts.EventsChannelLabel, nil)
	if err != nil {
		t.Fatal(err)
	}
	messages := make(chan string, 64)
	events.OnMessage(func(message webrtc.DataChannelMessage) { messages <- string(message.Data) })
	events.OnOpen(func() {
		for _, command := range opening {
			_ = events.SendText(command)
		}
	})
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(client)
	if err := client.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	answer, _ := h.post("whep", token, client.LocalDescription().SDP)
	if err := client.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	return answer, messages
}

func mintKind(t *testing.T, h *rtcHarness, identity, role, kind string) string {
	t.Helper()
	now := time.Now().Unix()
	claims := mediacontracts.TokenClaims{Audience: "beam-media", KeyID: "k1", Project: "mprj_test", Session: "msn_test", Role: role,
		Identity: identity, IssuedAt: now, Expires: now + 3600, Nonce: "nonce-" + identity + "-000000001"}
	if kind != "" {
		claims.Kind = &kind
	}
	token, err := mediacontracts.MintToken(claims, h.key)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func waitEvent(t *testing.T, messages chan string, eventType, identity string) mediacontracts.Participant {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case message := <-messages:
			var event struct {
				Type         string                       `json:"type"`
				Participant  mediacontracts.Participant   `json:"participant"`
				Participants []mediacontracts.Participant `json:"participants"`
			}
			_ = json.Unmarshal([]byte(message), &event)
			if event.Type != eventType {
				continue
			}
			for _, participant := range append(event.Participants, event.Participant) {
				if participant.Identity == identity {
					return participant
				}
			}
		case <-deadline:
			t.Fatalf("no %s for %s", eventType, identity)
		}
	}
}

func TestBotTokenThroughWHEP(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	var mu sync.Mutex
	var joined []*mediacontracts.ParticipantJoinedBody
	h.session.opts.SessionEvent = func(body any) {
		if value, ok := body.(*mediacontracts.ParticipantJoinedBody); ok {
			mu.Lock()
			joined = append(joined, value)
			mu.Unlock()
		}
	}
	_, alice := whepWithEvents(t, h, mintKind(t, h, "alice", mediacontracts.RolePublish, ""))
	waitEvent(t, alice, "welcome", "alice")
	answer, bot := whepWithEvents(t, h, mintKind(t, h, "notetaker", mediacontracts.RoleSubscribe, mediacontracts.KindBot),
		`{"type":"set_activities","id":"c1","activities":["recording"]}`)
	if got := fmtpOf(t, answer, "0"); got != mediacontracts.OpusFmtpWHEPSlot {
		t.Fatalf("WHEP audio slot fmtp = %q, want %q", got, mediacontracts.OpusFmtpWHEPSlot)
	}
	if self := waitEvent(t, bot, "welcome", "notetaker"); self.Kind != mediacontracts.KindBot {
		t.Fatalf("the bot in its own welcome: %+v", self)
	}
	if seen := waitEvent(t, alice, "participant_joined", "notetaker"); seen.Kind != mediacontracts.KindBot {
		t.Fatalf("the bot as alice sees it: %+v", seen)
	}
	if seen := waitEvent(t, alice, "participant_updated", "notetaker"); strings.Join(seen.Activities, ",") != "recording" {
		t.Fatalf("the bot's activities as alice sees them: %+v", seen)
	}
	mu.Lock()
	defer mu.Unlock()
	kinds := map[string]string{}
	for _, body := range joined {
		kinds[body.Identity] = body.ParticipantKind
	}
	if kinds["notetaker"] != mediacontracts.KindBot || kinds["alice"] != "" {
		t.Fatalf("participant_joined kinds = %v", kinds)
	}
}

func TestListenerLearnsItsFirstActivities(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	_, messages := whepWithEvents(t, h, mintKind(t, h, "listener-1", mediacontracts.RoleSubscribe, ""),
		`{"type":"set_activities","id":"c1","activities":["translating"]}`)
	if own := waitEvent(t, messages, "participant_updated", "listener-1"); strings.Join(own.Activities, ",") != "translating" {
		t.Fatalf("own participant_updated: %+v", own)
	}
}

func TestWHEPSlotKeepsRED(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	engine := &webrtc.MediaEngine{}
	for _, codec := range []webrtc.RTPCodecParameters{
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
			SDPFmtpLine: "minptime=10;useinbandfec=1"}, PayloadType: 111},
		{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: mimeTypeRED, ClockRate: 48000, Channels: 2, SDPFmtpLine: "111/111"},
			PayloadType: 63},
	} {
		if err := engine.RegisterCodec(codec, webrtc.RTPCodecTypeAudio); err != nil {
			t.Fatal(err)
		}
	}
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := h.post("whep", mintKind(t, h, "red-listener", mediacontracts.RoleSubscribe, ""), offer.SDP)
	if got := fmtpOf(t, answer, "0"); got != mediacontracts.OpusFmtpWHEPSlot {
		t.Fatalf("slot fmtp = %q", got)
	}
	if !strings.Contains(answer, "a=rtpmap:63 red/48000/2") {
		t.Fatalf("RED dropped from the slot:\n%s", answer)
	}
}
