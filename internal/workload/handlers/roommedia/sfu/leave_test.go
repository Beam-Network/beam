package sfu

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

type rtcHarness struct {
	t       *testing.T
	session *Session
	server  *httptest.Server
	key     ed25519.PrivateKey
	nonce   atomic.Int64
	left    chan string

	shape    func(net.PacketConn) net.PacketConn
	feedback bool

	grant    func(token string) string
	answered map[string]http.Header

	simulcast bool
}

func newRTCHarness(t *testing.T, grace time.Duration) *rtcHarness {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	factory, err := NewAPIFactory(Network{})
	if err != nil {
		t.Fatal(err)
	}
	h := &rtcHarness{t: t, key: private, left: make(chan string, 16)}
	reporter, err := usage.New(usage.Config{WorkloadID: "w1", SessionID: "msn_test", NodeID: "sfu-1", WorkerID: "worker-1",
		Role: mediacontracts.RoleSFU}, private)
	if err != nil {
		t.Fatal(err)
	}
	session, err := NewSession(Options{SessionID: "msn_test", NodeID: "sfu-1", Role: mediacontracts.RoleSFU, Factory: factory, Usage: reporter,
		PublisherGrace: grace, SessionEvent: func(body any) {
			if left, ok := body.(*mediacontracts.ParticipantLeftBody); ok {
				select {
				case h.left <- left.Identity + ":" + left.Reason:
				default:
				}
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	project := "mprj_test"
	view := &mediacontracts.Topology{SessionID: "msn_test", ProjectID: &project, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(),
		Epoch: 1}
	verifier := mediacontracts.NewTokenVerifier(mediacontracts.TokenVerifyContext{Audience: "beam-media", Project: project,
		Session: "msn_test", Keys: []mediacontracts.TokenKey{{KeyID: "k1", PublicKey: mediacontracts.B64URL(public)}}})
	session.mu.Lock()
	session.view, session.verifier, session.accepting = view, verifier, true
	session.mu.Unlock()
	h.session = session
	h.server = httptest.NewServer(session.Handler())
	t.Cleanup(func() {
		h.server.Close()
		session.Close()
		_ = factory.Close()
	})
	return h
}

func (h *rtcHarness) token(identity string) string {
	h.t.Helper()
	now := time.Now().Unix()
	token, err := mediacontracts.MintToken(mediacontracts.TokenClaims{Audience: "beam-media", KeyID: "k1", Project: "mprj_test",
		Session: "msn_test", Role: mediacontracts.RolePublish, Identity: identity, IssuedAt: now, Expires: now + 3600,
		Nonce: fmt.Sprintf("nonce-%s-%012d", identity, h.nonce.Add(1))}, h.key)
	if err != nil {
		h.t.Fatal(err)
	}
	return token
}

func (h *rtcHarness) lookup(kind, location string) resource {
	return h.session.lookup(kind, location[strings.LastIndex(location, "/")+1:])
}

func (h *rtcHarness) lostCount() int {
	h.session.mu.RLock()
	defer h.session.mu.RUnlock()
	return len(h.session.lostWHIPs)
}

func (h *rtcHarness) participants() int {
	h.session.mu.RLock()
	defer h.session.mu.RUnlock()
	return len(h.session.participants)
}

func (h *rtcHarness) post(path, token, offer string) (string, string) {
	h.t.Helper()
	target := h.server.URL + "/v1/rtc/msn_test/" + path
	if h.grant != nil {
		target += "?receipt_grant=" + h.grant(token)
	}
	request, _ := http.NewRequest(http.MethodPost, target, strings.NewReader(offer))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/sdp")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusCreated {
		h.t.Fatalf("%s: %d %s", path, response.StatusCode, body)
	}
	if h.answered == nil {
		h.answered = map[string]http.Header{}
	}
	h.answered[path] = response.Header
	return string(body), response.Header.Get("Location")
}

func (h *rtcHarness) delete(location, token string) chan int {
	done := make(chan int, 1)
	go func() {
		request, _ := http.NewRequest(http.MethodDelete, h.server.URL+location, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			done <- -1
			return
		}
		response.Body.Close()
		done <- response.StatusCode
	}()
	return done
}

type gate struct {
	net.PacketConn
	dead atomic.Bool
}

func (g *gate) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := g.PacketConn.ReadFrom(p)
		if err != nil || !g.dead.Load() {
			return n, addr, err
		}
	}
}

func (g *gate) WriteTo(p []byte, addr net.Addr) (int, error) {
	if g.dead.Load() {
		return len(p), nil
	}
	return g.PacketConn.WriteTo(p, addr)
}

type rtcClient struct {
	h        *rtcHarness
	identity string
	token    string
	gate     *gate
	pub, sub *webrtc.PeerConnection
	whip     string
	whep     string
	stop     chan struct{}
	events   *webrtc.DataChannel
	received atomic.Int64
	video    atomic.Int64
	padding  atomic.Int64

	mediaBytes, overheadBytes atomic.Int64

	keyframeRequests atomic.Int64
}

func (h *rtcHarness) join(identity string) *rtcClient {
	h.t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		h.t.Fatal(err)
	}
	g := &gate{PacketConn: conn}
	if h.shape != nil {
		g.PacketConn = h.shape(conn)
	}
	settings := webrtc.SettingEngine{}
	settings.SetICEUDPMux(webrtc.NewICEUDPMux(nil, g))
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	engine := &webrtc.MediaEngine{}
	_ = engine.RegisterDefaultCodecs()
	registry := &interceptor.Registry{}
	if h.feedback {
		if err := webrtc.RegisterDefaultInterceptors(engine, registry); err != nil {
			h.t.Fatal(err)
		}
	}
	if h.simulcast {
		if err := webrtc.ConfigureSimulcastExtensionHeaders(engine); err != nil {
			h.t.Fatal(err)
		}
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(engine), webrtc.WithInterceptorRegistry(registry))
	c := &rtcClient{h: h, identity: identity, token: h.token(identity), gate: g, stop: make(chan struct{})}
	h.t.Cleanup(func() { _ = conn.Close() })

	sub, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		h.t.Fatal(err)
	}
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := sub.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			h.t.Fatal(err)
		}
	}
	sub.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		video := remote.Kind() == webrtc.RTPCodecTypeVideo
		var stream usage.Stream
		for {
			packet, attributes, err := remote.ReadRTP()
			if err != nil {
				return
			}
			media, overhead, _ := stream.PacketBytes(packet, attributes)
			c.mediaBytes.Add(int64(media))
			c.overheadBytes.Add(int64(overhead))
			c.received.Add(1)
			switch {
			case video && packet.Padding && len(packet.Payload) == 0:
				c.padding.Add(1)
			case video:
				c.video.Add(1)
			}
		}
	})
	events, err := sub.CreateDataChannel(mediacontracts.EventsChannelLabel, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	var subscribeMu sync.Mutex
	subscribed := map[string]bool{}
	command := 0
	subscribe := func(track mediacontracts.Track) {
		subscribeMu.Lock()
		defer subscribeMu.Unlock()
		if subscribed[track.TrackID] || track.ParticipantID == "" {
			return
		}
		subscribed[track.TrackID] = true
		command++
		payload, _ := json.Marshal(map[string]any{"type": "subscribe", "id": fmt.Sprintf("c%d", command), "track_id": track.TrackID})
		_ = events.SendText(string(payload))
	}
	var self string
	events.OnMessage(func(message webrtc.DataChannelMessage) {
		var head struct {
			Type          string                 `json:"type"`
			ParticipantID string                 `json:"participant_id"`
			Tracks        []mediacontracts.Track `json:"tracks"`
			Track         mediacontracts.Track   `json:"track"`
		}
		if json.Unmarshal(message.Data, &head) != nil {
			return
		}
		switch head.Type {
		case "welcome":
			self = head.ParticipantID
			for _, track := range head.Tracks {
				if track.ParticipantID != self {
					subscribe(track)
				}
			}
		case "track_published":
			if head.Track.ParticipantID != self {
				subscribe(head.Track)
			}
		}
	})
	c.sub, c.events = sub, events
	answerSDP, location := h.post("whep", c.token, offerOf(h.t, sub))
	if err := sub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answerSDP}); err != nil {
		h.t.Fatal(err)
	}
	c.whep = location

	pub, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		h.t.Fatal(err)
	}
	vp8 := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
	video, _ := webrtc.NewTrackLocalStaticRTP(vp8, "video", identity)

	layers := []*webrtc.TrackLocalStaticRTP{video}
	sizes := []int{600}
	if h.simulcast {
		video, _ = webrtc.NewTrackLocalStaticRTP(vp8, "video", identity, webrtc.WithRTPStreamID("q"))
		high, _ := webrtc.NewTrackLocalStaticRTP(vp8, "video", identity, webrtc.WithRTPStreamID("h"))
		layers, sizes = []*webrtc.TrackLocalStaticRTP{video, high}, []int{280, 800}
	}
	audio, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", identity)
	var camera *webrtc.RTPTransceiver
	for _, track := range []webrtc.TrackLocal{video, audio} {
		transceiver, err := pub.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
		if err != nil {
			h.t.Fatal(err)
		}
		if track != video {
			continue
		}
		camera = transceiver
		for _, layer := range layers[1:] {
			if err := transceiver.Sender().AddEncoding(layer); err != nil {
				h.t.Fatal(err)
			}
		}
		if !h.simulcast {
			continue
		}
		sender := transceiver.Sender()
		for _, layer := range layers {
			rid := layer.RID()
			go func() {
				for {
					var packets []rtcp.Packet
					var err error
					if rid == "" {
						packets, _, err = sender.ReadRTCP()
					} else {
						packets, _, err = sender.ReadSimulcastRTCP(rid)
					}
					if err != nil {
						return
					}
					for _, packet := range packets {
						switch packet.(type) {
						case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
							c.keyframeRequests.Add(1)
						}
					}
				}
			}()
		}
	}
	answerSDP, location = h.post("whip", c.token, offerOf(h.t, pub))
	if err := pub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answerSDP}); err != nil {
		h.t.Fatal(err)
	}
	c.pub, c.whip = pub, location

	var midID, ridID uint8
	if h.simulcast {
		for _, extension := range camera.Sender().GetParameters().HeaderExtensions {
			switch extension.URI {
			case sdp.SDESMidURI:
				midID = uint8(extension.ID)
			case sdp.SDESRTPStreamIDURI:
				ridID = uint8(extension.ID)
			}
		}
	}
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		var sequence uint16
		var timestamp uint32
		for {
			select {
			case <-c.stop:
				return
			case <-ticker.C:
			}
			sequence++
			timestamp += 1800
			keyframe := sequence%50 == 1

			payload := []byte{0x10, 0x00, 0x00, 0x00, 0x9d, 0x01, 0x2a, 0x40, 0x01, 0xf0, 0x00}
			if !keyframe {
				payload = []byte{0x10, 0x01, 0x01, 0x00, 0x00}
			}
			for index, layer := range layers {
				frame := append(append([]byte(nil), payload...), bytes.Repeat([]byte{0x55}, sizes[index])...)
				packet := &rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: sequence, Timestamp: timestamp}, Payload: frame}
				if midID != 0 && ridID != 0 {
					_ = packet.Header.SetExtension(midID, []byte(camera.Mid()))
					_ = packet.Header.SetExtension(ridID, []byte(layer.RID()))
				}
				_ = layer.WriteRTP(packet)
			}
			_ = audio.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: sequence, Timestamp: timestamp / 2}, Payload: bytes.Repeat([]byte{0x77}, 80)})
		}
	}()
	return c
}

func offerOf(t *testing.T, pc *webrtc.PeerConnection) string {
	t.Helper()
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	return pc.LocalDescription().SDP
}

func waitFor(t *testing.T, what string, within time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (h *rtcHarness) waitLeft(identity string, within time.Duration) (string, time.Duration) {
	start := time.Now()
	deadline := time.After(within)
	for {
		select {
		case left := <-h.left:
			if strings.HasPrefix(left, identity+":") {
				return strings.TrimPrefix(left, identity+":"), time.Since(start)
			}
		case <-deadline:
			return "", time.Since(start)
		}
	}
}

func twoInACall(t *testing.T, grace time.Duration) (*rtcHarness, *rtcClient, *rtcClient) {
	t.Helper()
	h := newRTCHarness(t, grace)
	a := h.join("guest-a")
	b := h.join("guest-b")
	t.Cleanup(func() {
		for _, c := range []*rtcClient{a, b} {
			select {
			case <-c.stop:
			default:
				close(c.stop)
			}
			_ = c.pub.Close()
			_ = c.sub.Close()
		}
	})
	waitFor(t, "both participants", 10*time.Second, func() bool { return h.participants() == 2 })
	waitFor(t, "media both ways", 15*time.Second, func() bool { return a.received.Load() > 20 && b.received.Load() > 20 })
	return h, a, b
}

func (h *rtcHarness) tracksOf(identity string) (published, detached int) {
	h.session.mu.RLock()
	defer h.session.mu.RUnlock()
	for _, track := range h.session.tracks {
		if track.identity == identity {
			published++
			if track.waitsForPublisher() {
				detached++
			}
		}
	}
	return published, detached
}

func TestRemoteCloseWithoutDeleteEndsParticipant(t *testing.T) {
	grace := 600 * time.Millisecond
	h, _, b := twoInACall(t, grace)
	close(b.stop)
	closed := time.Now()
	_ = b.sub.Close()
	_ = b.pub.Close()
	waitFor(t, "guest-b's tracks detached", 2*time.Second, func() bool {
		published, detached := h.tracksOf("guest-b")
		return published == 2 && detached == 2
	})
	reason, _ := h.waitLeft("guest-b", 5*time.Second)
	if reason == "" {
		t.Fatalf("guest-b never left after closing its PeerConnections (participants %d): a ghost member", h.participants())
	}
	if elapsed := time.Since(closed); elapsed < grace {
		t.Fatalf("guest-b left after %s, before the publisher grace %s: its tracks must wait for a reconnection (S54)", elapsed, grace)
	}
	if published, _ := h.tracksOf("guest-b"); published != 0 || h.participants() != 1 {
		t.Fatalf("after the leave: %d tracks of guest-b, %d participants", published, h.participants())
	}
	if reason != "timeout" {
		t.Fatalf("leave reason %q, want timeout", reason)
	}
}

func TestVanishedPeerEndsParticipant(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for ICE's disconnected timeout (5 s)")
	}
	previous := disconnectRecheck
	disconnectRecheck = 300 * time.Millisecond
	t.Cleanup(func() { disconnectRecheck = previous })
	h, _, b := twoInACall(t, 300*time.Millisecond)
	close(b.stop)
	b.gate.dead.Store(true)
	if reason, after := h.waitLeft("guest-b", 20*time.Second); reason != "timeout" {
		t.Fatalf("guest-b left %q after %s, want timeout", reason, after)
	}
}

func TestDeleteThenCloseLeavesAtOnce(t *testing.T) {
	h, _, b := twoInACall(t, time.Minute)
	close(b.stop)
	_ = b.events.Close()
	for _, resource := range []struct {
		location string
		pc       *webrtc.PeerConnection
	}{{b.whep, b.sub}, {b.whip, b.pub}} {
		select {
		case status := <-h.delete(resource.location, b.token):
			if status != http.StatusOK {
				t.Fatalf("DELETE %s: status %d", resource.location, status)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("DELETE %s did not return", resource.location)
		}
		_ = resource.pc.Close()
	}
	if reason, after := h.waitLeft("guest-b", 2*time.Second); reason != "left" {
		t.Fatalf("guest-b left %q after %s, want left at once", reason, after)
	}
}

func TestSweepDropsConnectionsWhosePeerEnded(t *testing.T) {
	session, channel := testSession(t, mediacontracts.RoleSFU, time.Minute)
	participant, conn, track := publishing(t, session)
	t.Cleanup(func() {
		session.mu.Lock()
		defer session.mu.Unlock()
		if participant.graceEnd != nil {
			participant.graceEnd.Stop()
		}
	})
	session.sweepEnded()
	time.Sleep(50 * time.Millisecond)
	if conn.closed.Load() {
		t.Fatal("the sweep dropped a connection whose PeerConnection is alive")
	}
	_ = conn.pc.Close()
	session.sweepEnded()
	waitFor(t, "the ended connection lost", 2*time.Second, func() bool { return conn.closed.Load() })
	waitFor(t, "the track detached", 2*time.Second, func() bool {
		session.mu.RLock()
		defer session.mu.RUnlock()
		return track.waitsForPublisher() && participant.graceEnd != nil
	})
	if sent := events(t, channel, "track_state"); len(sent) != 1 || trackState(t, sent[0]).State != mediacontracts.TrackDetached {
		t.Fatalf("track_state events %d, want one detached", len(sent))
	}
}

func TestCloseThenDeleteLeavesAtOnce(t *testing.T) {
	for _, order := range []string{"whip-first", "whep-first"} {
		t.Run(order, func(t *testing.T) {
			h, _, b := twoInACall(t, time.Minute)
			close(b.stop)
			_ = b.sub.Close()
			_ = b.pub.Close()
			waitFor(t, "guest-b's tracks detached", 2*time.Second, func() bool {
				published, detached := h.tracksOf("guest-b")
				return published == 2 && detached == 2
			})
			waitFor(t, "guest-b's WHEP closed", 2*time.Second, func() bool { return h.lookup("whep", b.whep) == nil })
			locations := []string{b.whip, b.whep}
			if order == "whep-first" {
				locations = []string{b.whep, b.whip}
			}
			for _, location := range locations {
				want := http.StatusOK
				if strings.Contains(location, "/whep/") {
					want = http.StatusNotFound
				}
				select {
				case status := <-h.delete(location, b.token):
					if status != want {
						t.Fatalf("DELETE %s: status %d, want %d", location, status, want)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("DELETE %s did not return", location)
				}
			}
			if reason, after := h.waitLeft("guest-b", time.Second); reason != "left" {
				t.Fatalf("guest-b left %q after %s, want left at the WHIP DELETE (grace 1 min)", reason, after)
			}
			if published, _ := h.tracksOf("guest-b"); published != 0 {
				t.Fatalf("%d tracks of guest-b still published", published)
			}
			if h.lostCount() != 0 {
				t.Fatalf("%d lost WHIP resources still kept", h.lostCount())
			}
		})
	}
}

func TestLostWHIPDeleteNeedsItsOwner(t *testing.T) {
	h, a, b := twoInACall(t, time.Minute)
	close(b.stop)
	_ = b.pub.Close()
	waitFor(t, "guest-b's tracks detached", 2*time.Second, func() bool {
		_, detached := h.tracksOf("guest-b")
		return detached == 2
	})
	if status := <-h.delete(b.whip, a.token); status != http.StatusForbidden {
		t.Fatalf("DELETE of guest-b's lost WHIP with guest-a's token: status %d, want 403", status)
	}
	if published, detached := h.tracksOf("guest-b"); published != 2 || detached != 2 {
		t.Fatalf("after a refused DELETE: %d tracks, %d detached", published, detached)
	}
	if status := <-h.delete(b.whip, b.token); status != http.StatusOK {
		t.Fatalf("DELETE of its lost WHIP by its owner: status %d", status)
	}
}

func TestReattachedLostWHIPIsForgotten(t *testing.T) {
	session, _ := testSession(t, mediacontracts.RoleSFU, time.Minute)
	participant, conn, track := publishing(t, session)
	conn.lost()
	t.Cleanup(func() {
		session.mu.Lock()
		defer session.mu.Unlock()
		if participant.graceEnd != nil {
			participant.graceEnd.Stop()
		}
	})
	if session.lostWHIP(conn.id) != conn {
		t.Fatal("the lost WHIP is not kept for its DELETE")
	}
	next := &publisherConn{id: "r_2", session: session, participant: participant, tracks: map[string]*Track{"0": track}}
	session.mu.Lock()
	track.attach(next)
	participant.whips[next.id] = next
	session.publishers[next.id] = next
	session.pruneLostLocked(participant)
	session.endGraceLocked(participant)
	session.mu.Unlock()
	if session.lostWHIP(conn.id) != nil || session.deleteLost(conn) {
		t.Fatal("a lost WHIP whose tracks were taken back still ends them on DELETE")
	}
	if !track.ownedBy(next) {
		t.Fatal("the reattached track lost its new publisher")
	}
}
