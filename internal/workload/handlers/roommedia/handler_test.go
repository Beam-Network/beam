package roommedia

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestWorkerSFUForwardsOpaqueRTPPayloadUnchanged(t *testing.T) {
	media, err := newSFU(Config{MaxViewers: 2}, "opaque-room", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	server := httptest.NewServer(publisherSession(media.Handler(serverURLPlaceholder)))
	defer server.Close()

	publisher, err := newTestPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8,
		ClockRate: 90_000}, "video-main", "opaque-stream")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publisher.AddTrack(track); err != nil {
		t.Fatal(err)
	}
	answer := exchangeTestSDP(t, publisher, server.URL+"/v1/rooms/opaque-room/whip")
	if err := publisher.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	waitPeerConnected(t, publisher)
	if err := track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96,
		SequenceNumber: 1, Timestamp: 1, SSRC: 7}, Payload: []byte("prime-track")}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		media.mu.RLock()
		ready := len(media.tracks) == 1
		media.mu.RUnlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("publisher track did not reach Worker")
		}
		time.Sleep(10 * time.Millisecond)
	}

	viewer, err := newTestPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	received := make(chan []byte, 1)
	viewer.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		packet, _, readErr := remote.ReadRTP()
		if readErr == nil {
			received <- append([]byte(nil), packet.Payload...)
		}
	})
	if _, err := viewer.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	answer = exchangeTestSDP(t, viewer, server.URL+"/v1/rooms/opaque-room/whep")
	if err := viewer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	waitPeerConnected(t, viewer)

	payload := bytes.Repeat([]byte{0xa7, 0x31, 0x5c, 0xe2}, 256)
	if err := track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96,
		SequenceNumber: 2, Timestamp: 3001, SSRC: 7}, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if !bytes.Equal(got, payload) {
			t.Fatalf("opaque payload changed: got=%d bytes want=%d", len(got), len(payload))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("viewer did not receive opaque Worker payload")
	}
}

func TestWorkerSFURetainsFlowAndViewerDuringPublisherReconnectGrace(t *testing.T) {
	media, err := newSFU(Config{MaxViewers: 2, PublisherReconnectGrace: 2 * time.Second},
		"reconnect-room", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	server := httptest.NewServer(publisherSession(media.Handler("http://worker.example.test/v1/rooms/reconnect-room")))
	defer server.Close()
	baseURL := server.URL + "/v1/rooms/reconnect-room"

	firstPublisher, firstTrack := connectTestPublisherWithTrackID(t, baseURL, "video-main")
	defer firstPublisher.Close()
	writeTestPacket(t, firstTrack, 1, []byte("prime-track"))
	waitWorkerTracks(t, media, 1)
	media.mu.RLock()
	stableTrack := media.tracks["video-main"].local
	media.mu.RUnlock()

	viewer, received := connectTestViewer(t, baseURL)
	defer viewer.Close()
	writeTestPacket(t, firstTrack, 2, []byte("before-reconnect"))
	waitTestPayload(t, received, []byte("before-reconnect"))

	deleteTestParticipant(t, baseURL, "publisher")
	select {
	case <-media.publisherClosed:
		t.Fatal("media flow ended before the publisher reconnect grace elapsed")
	case <-time.After(100 * time.Millisecond):
	}

	secondPublisher, secondTrack := connectTestPublisherWithTrackID(t, baseURL, "video-reconnected")
	defer secondPublisher.Close()
	writeTestPacket(t, secondTrack, 3, []byte("after-reconnect"))
	waitTestPayload(t, received, []byte("after-reconnect"))

	media.mu.RLock()
	gotTrack := media.tracks["video-main"].local
	activePublisher := media.publisher
	media.mu.RUnlock()
	if gotTrack != stableTrack {
		t.Fatal("publisher reconnect replaced the track already attached to the viewer")
	}
	if activePublisher == nil {
		t.Fatal("replacement publisher is not active")
	}
	select {
	case <-media.publisherClosed:
		t.Fatal("stale publisher disconnect ended the replacement flow")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWorkerSFUEndsFlowAfterPublisherReconnectGrace(t *testing.T) {
	media, err := newSFU(Config{MaxViewers: 2, PublisherReconnectGrace: 50 * time.Millisecond},
		"expired-room", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	server := httptest.NewServer(publisherSession(media.Handler("http://worker.example.test/v1/rooms/expired-room")))
	defer server.Close()
	baseURL := server.URL + "/v1/rooms/expired-room"

	publisher, _ := connectTestPublisher(t, baseURL)
	defer publisher.Close()
	deleteTestParticipant(t, baseURL, "publisher")
	select {
	case <-media.publisherClosed:
	case <-time.After(time.Second):
		t.Fatal("media flow remained active after the publisher reconnect grace elapsed")
	}
}

func TestMediaTrackRebasesRTPAfterPublisherReconnect(t *testing.T) {
	track := &mediaTrack{kind: webrtc.RTPCodecTypeVideo.String(),
		codec: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90_000}}
	first := &webrtc.PeerConnection{}
	second := &webrtc.PeerConnection{}
	track.rebase.activate(first)
	before := &rtp.Packet{Header: rtp.Header{SequenceNumber: 32_000, Timestamp: 900_000}}
	if !track.rebasePacket(first, before) {
		t.Fatal("first publisher packet was rejected")
	}
	last := &rtp.Packet{Header: rtp.Header{SequenceNumber: 32_001, Timestamp: 903_000}}
	if !track.rebasePacket(first, last) {
		t.Fatal("first publisher continuation was rejected")
	}

	track.rebase.activate(second)
	after := &rtp.Packet{Header: rtp.Header{SequenceNumber: 1, Timestamp: 100}}
	if !track.rebasePacket(second, after) {
		t.Fatal("replacement publisher packet was rejected")
	}
	if after.SequenceNumber != 32_002 || after.Timestamp != 906_000 {
		t.Fatalf("rebased packet = seq %d timestamp %d", after.SequenceNumber, after.Timestamp)
	}
	if track.rebasePacket(first, &rtp.Packet{}) {
		t.Fatal("stale publisher packet was accepted")
	}
}

func connectTestPublisher(t *testing.T, baseURL string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP) {
	return connectTestPublisherWithTrackID(t, baseURL, "video-main")
}

func connectTestPublisherWithTrackID(t *testing.T, baseURL, trackID string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP) {
	t.Helper()
	publisher, err := newTestPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8,
		ClockRate: 90_000}, trackID, "opaque-stream")
	if err != nil {
		_ = publisher.Close()
		t.Fatal(err)
	}
	if _, err := publisher.AddTrack(track); err != nil {
		_ = publisher.Close()
		t.Fatal(err)
	}
	answer := exchangeTestSDP(t, publisher, baseURL+"/whip")
	if err := publisher.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		_ = publisher.Close()
		t.Fatal(err)
	}
	waitPeerConnected(t, publisher)
	return publisher, track
}

func connectTestViewer(t *testing.T, baseURL string) (*webrtc.PeerConnection, <-chan []byte) {
	t.Helper()
	viewer, err := newTestPeerConnection()
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan []byte, 16)
	viewer.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, readErr := remote.ReadRTP()
			if readErr != nil {
				return
			}
			received <- append([]byte(nil), packet.Payload...)
		}
	})
	if _, err := viewer.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		_ = viewer.Close()
		t.Fatal(err)
	}
	answer := exchangeTestSDP(t, viewer, baseURL+"/whep")
	if err := viewer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		_ = viewer.Close()
		t.Fatal(err)
	}
	waitPeerConnected(t, viewer)
	return viewer, received
}

func writeTestPacket(t *testing.T, track *webrtc.TrackLocalStaticRTP, sequence uint16, payload []byte) {
	t.Helper()
	if err := track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96,
		SequenceNumber: sequence, Timestamp: uint32(sequence) * 3_000, SSRC: 7}, Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func waitWorkerTracks(t *testing.T, media *sfu, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		media.mu.RLock()
		actual := len(media.tracks)
		media.mu.RUnlock()
		ready := actual == count
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker tracks = %d, want %d", actual, count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitTestPayload(t *testing.T, received <-chan []byte, expected []byte) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case payload := <-received:
			if bytes.Equal(payload, expected) {
				return
			}
		case <-deadline.C:
			t.Fatalf("viewer did not receive payload %q", expected)
		}
	}
}

func deleteTestParticipant(t *testing.T, baseURL, participantID string) {
	t.Helper()
	request, _ := http.NewRequest(http.MethodDelete, baseURL+"/participants/"+participantID, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("delete participant status = %d", response.StatusCode)
	}
}

const serverURLPlaceholder = "http://worker.example.test/v1/rooms/opaque-room"

func publisherSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		next.ServeHTTP(response, request.WithContext(context.WithValue(request.Context(), publisherAccessKey{}, true)))
	})
}

func exchangeTestSDP(t *testing.T, peer *webrtc.PeerConnection, endpoint string) string {
	t.Helper()
	offer, err := peer.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(peer)
	if err := peer.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	request, _ := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(peer.LocalDescription().SDP))
	request.Header.Set("Content-Type", "application/sdp")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("signaling status=%d body=%s err=%v", response.StatusCode, payload, err)
	}
	return string(payload)
}

func waitPeerConnected(t *testing.T, peer *webrtc.PeerConnection) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for peer.ConnectionState() != webrtc.PeerConnectionStateConnected {
		if time.Now().After(deadline) {
			t.Fatalf("PeerConnection state = %s", peer.ConnectionState())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newTestPeerConnection() (*webrtc.PeerConnection, error) {
	settings := webrtc.SettingEngine{}
	settings.SetReceiveMTU(mediaReceiveMTU)
	return webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
}

func TestWorkerMediaBuildsTemporaryTURNCredentials(t *testing.T) {
	configuration := buildPeerConfiguration(Config{ICEServers: []string{
		"stun:stun.example.test:3478", "turns:turn.example.test:443?transport=tcp",
	}, TURNSecret: "shared-secret", TURNCredentialTTL: time.Hour, TURNUsernamePrefix: "beam"},
		"media-session", time.Now().Add(2*time.Hour))
	if len(configuration.ICEServers) != 2 {
		t.Fatalf("ICE servers = %d", len(configuration.ICEServers))
	}
	if configuration.ICEServers[0].Username != "" || configuration.ICEServers[0].Credential != nil {
		t.Fatal("STUN server unexpectedly received TURN credentials")
	}
	turn := configuration.ICEServers[1]
	if turn.Username == "" || turn.Credential == nil || turn.CredentialType.String() != "password" {
		t.Fatalf("TURN credentials = %#v", turn)
	}
}

func TestWorkerMediaRejectsPlaintextDowngrade(t *testing.T) {
	spec := mediaSpec(t, "work", "session")
	var worker contracts.RoomWorkerSpec[contracts.MediaUnitDetails]
	if err := json.Unmarshal(spec.Payload, &worker); err != nil {
		t.Fatal(err)
	}
	worker.Details.Protection = contracts.MediaProtection{}
	spec.Payload, _ = json.Marshal(worker)
	if err := NewHandler(testMediaConfig()).Validate(spec); err == nil {
		t.Fatal("Worker accepted an unprotected WebRTC workload")
	}
}

func TestWorkerMediaRequiresPinnedHTTPSAdvertiseURL(t *testing.T) {
	spec := mediaSpec(t, "work", "session")
	for _, advertiseURL := range []string{"", "http://127.0.0.1:{port}", "https://user@127.0.0.1:{port}",
		"https://127.0.0.1:{port}?token=value", "https://127.0.0.1:{port}#fragment", "/v1/media"} {
		handler := NewHandler(Config{ListenAddress: "127.0.0.1:0", AdvertiseURL: advertiseURL})
		if err := handler.Validate(spec); err == nil {
			t.Fatalf("Worker accepted media advertise URL %q", advertiseURL)
		}
		if err := handler.PrepareListener(); err == nil {
			_ = handler.Close()
			t.Fatalf("Worker bound media listener for advertise URL %q", advertiseURL)
		}
	}
	handler := NewHandler(testMediaConfig())
	t.Cleanup(func() { _ = handler.Close() })
	if err := handler.PrepareListener(); err != nil {
		t.Fatal(err)
	}
	if err := handler.Validate(spec); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerMediaAdmissionMatchesTeamRuntime(t *testing.T) {
	cases := map[string]func(*contracts.RoomWorkerSpec[contracts.MediaUnitDetails]){
		"lifetime over 23 hours": func(worker *contracts.RoomWorkerSpec[contracts.MediaUnitDetails]) {
			worker.Identity.ExpiresAt = time.Now().Add(24 * time.Hour).UTC()
		},
		"data track": func(worker *contracts.RoomWorkerSpec[contracts.MediaUnitDetails]) {
			worker.Details.Tracks = append(worker.Details.Tracks, contracts.MediaTrack{TrackID: "data-main", Kind: "data"})
		},
		"duplicate track id": func(worker *contracts.RoomWorkerSpec[contracts.MediaUnitDetails]) {
			worker.Details.Tracks = append(worker.Details.Tracks, contracts.MediaTrack{TrackID: "video-main", Kind: "audio"})
		},
		"source as target": func(worker *contracts.RoomWorkerSpec[contracts.MediaUnitDetails]) {
			worker.Targets = []contracts.RoomWorkerTarget{{MemberID: worker.Identity.SourceMemberID}}
		},
		"replay": func(worker *contracts.RoomWorkerSpec[contracts.MediaUnitDetails]) { worker.Details.Replay = true },
	}
	handler := NewHandler(testMediaConfig())
	if err := handler.Validate(mediaSpec(t, "work", "session")); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := mediaSpec(t, "work", "session")
			var worker contracts.RoomWorkerSpec[contracts.MediaUnitDetails]
			if err := json.Unmarshal(spec.Payload, &worker); err != nil {
				t.Fatal(err)
			}
			mutate(&worker)
			spec.Payload, _ = json.Marshal(worker)
			if err := handler.Validate(spec); err == nil {
				t.Fatal("Worker admitted media outside the team runtime contract")
			}
		})
	}
}

func TestWorkerMediaRuntimePublishesProtectedSFUEndpoint(t *testing.T) {
	spec := mediaSpec(t, "work", "session")
	progress := make(chan map[string]string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	ctx = workloadprogress.WithReporter(ctx, func(value map[string]string) { progress <- value })
	done := make(chan error, 1)
	handler := NewHandler(testMediaConfig())
	t.Cleanup(func() { _ = handler.Close() })
	go func() {
		_, executeErr := handler.Execute(ctx, spec)
		done <- executeErr
	}()

	var details contracts.MediaProgressDetails
	select {
	case value := <-progress:
		if err := json.Unmarshal([]byte(value["room_progress_details"]), &details); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker media runtime did not report readiness")
	}
	if details.Runtime == nil || details.Runtime.Transport != "worker_sfu" ||
		!strings.HasPrefix(details.Runtime.BaseURL, "https://127.0.0.1:") || len(details.Runtime.TLSCertificateSHA256) != 64 {
		t.Fatalf("runtime = %#v", details.Runtime)
	}
	request, _ := http.NewRequest(http.MethodGet, details.Runtime.BaseURL, nil)
	if response, err := http.DefaultClient.Do(request); err == nil {
		response.Body.Close()
		t.Fatal("unpinned client trusted the worker media certificate")
	}
	client := pinnedMediaClient(t, details.Runtime.TLSCertificateSHA256)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", response.StatusCode)
	}
	request, _ = http.NewRequest(http.MethodGet, details.Runtime.BaseURL, nil)
	request.Header.Set("Authorization", "Bearer "+details.Runtime.ViewerAccessToken)
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authorized status = %d", response.StatusCode)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker media runtime did not stop")
	}
}

func TestWorkerMediaTokensAuthorizeByRole(t *testing.T) {
	spec := mediaSpec(t, "roles", "roles-session")
	progress := make(chan map[string]string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	ctx = workloadprogress.WithReporter(ctx, func(value map[string]string) {
		select {
		case progress <- value:
		default:
		}
	})
	done := make(chan error, 1)
	handler := NewHandler(testMediaConfig())
	t.Cleanup(func() { _ = handler.Close() })
	go func() {
		_, executeErr := handler.Execute(ctx, spec)
		done <- executeErr
	}()
	var details contracts.MediaProgressDetails
	select {
	case value := <-progress:
		if err := json.Unmarshal([]byte(value["room_progress_details"]), &details); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker media runtime did not report readiness")
	}
	runtime := details.Runtime
	if runtime == nil || runtime.SchemaVersion != contracts.RoomMediaRuntimeSchema ||
		!contracts.ValidRoomWorkerAccessToken(runtime.PublisherAccessToken) ||
		!contracts.ValidRoomWorkerAccessToken(runtime.ViewerAccessToken) ||
		runtime.PublisherAccessToken == runtime.ViewerAccessToken {
		t.Fatalf("runtime = %#v", runtime)
	}
	client := pinnedMediaClient(t, runtime.TLSCertificateSHA256)
	cases := []struct {
		name, method, path, token string
		want                      int
	}{
		{"no token", http.MethodGet, "", "", http.StatusUnauthorized},
		{"unknown token", http.MethodPost, "/whip", "unknown", http.StatusUnauthorized},
		{"viewer reads the session", http.MethodGet, "", runtime.ViewerAccessToken, http.StatusOK},
		{"viewer cannot publish", http.MethodPost, "/whip", runtime.ViewerAccessToken, http.StatusForbidden},
		{"viewer cannot remove the publisher", http.MethodDelete, "/participants/publisher", runtime.ViewerAccessToken, http.StatusForbidden},
		{"viewer cannot remove the publisher through an escaped room", http.MethodDelete, "%2Fother/participants/publisher",
			runtime.ViewerAccessToken, http.StatusForbidden},
		{"viewer views", http.MethodPost, "/whep", runtime.ViewerAccessToken, http.StatusBadRequest},
		{"viewer ends a viewer session", http.MethodDelete, "/participants/viewer-resource", runtime.ViewerAccessToken, http.StatusNoContent},
		{"publisher reads the session", http.MethodGet, "", runtime.PublisherAccessToken, http.StatusOK},
		{"publisher publishes", http.MethodPost, "/whip", runtime.PublisherAccessToken, http.StatusBadRequest},
		{"publisher views", http.MethodPost, "/whep", runtime.PublisherAccessToken, http.StatusBadRequest},
		{"publisher ends the publisher session", http.MethodDelete, "/participants/publisher", runtime.PublisherAccessToken, http.StatusNoContent},
	}
	for _, test := range cases {
		var body io.Reader
		if test.method == http.MethodPost {
			body = strings.NewReader("not an offer")
		}
		request, _ := http.NewRequest(test.method, runtime.BaseURL+test.path, body)
		if test.token != "" {
			request.Header.Set("Authorization", "Bearer "+test.token)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		response.Body.Close()
		if response.StatusCode != test.want {
			t.Errorf("%s: status = %d, want %d", test.name, response.StatusCode, test.want)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker media runtime did not stop")
	}
}

func TestWorkerMediaRuntimeMultiplexesConcurrentSessions(t *testing.T) {
	handler := NewHandler(testMediaConfig())
	t.Cleanup(func() { _ = handler.Close() })
	contexts := make([]context.CancelFunc, 0, 2)
	done := make(chan error, 2)
	runtimes := make([]*contracts.MediaRuntime, 0, 2)
	for index, sessionID := range []string{"session-a", "session-b"} {
		progress := make(chan map[string]string, 1)
		ctx, cancel := context.WithCancel(context.Background())
		contexts = append(contexts, cancel)
		ctx = workloadprogress.WithReporter(ctx, func(value map[string]string) { progress <- value })
		spec := mediaSpec(t, "work-"+sessionID, sessionID)
		go func() {
			_, executeErr := handler.Execute(ctx, spec)
			done <- executeErr
		}()
		select {
		case value := <-progress:
			var details contracts.MediaProgressDetails
			if err := json.Unmarshal([]byte(value["room_progress_details"]), &details); err != nil {
				t.Fatal(err)
			}
			if details.Runtime == nil {
				t.Fatalf("runtime %d is nil", index)
			}
			runtimes = append(runtimes, details.Runtime)
		case <-time.After(5 * time.Second):
			t.Fatalf("media session %d did not report readiness", index)
		}
	}
	if runtimes[0].BaseURL == runtimes[1].BaseURL {
		t.Fatal("concurrent media sessions share a route")
	}
	for _, runtime := range runtimes {
		request, _ := http.NewRequest(http.MethodGet, runtime.BaseURL, nil)
		request.Header.Set("Authorization", "Bearer "+runtime.PublisherAccessToken)
		response, err := pinnedMediaClient(t, runtime.TLSCertificateSHA256).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("authorized status = %d", response.StatusCode)
		}
	}
	for _, cancel := range contexts {
		cancel()
	}
	for range contexts {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent media runtime did not stop")
		}
	}
}

func testMediaConfig() Config {
	return Config{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"}
}

func pinnedMediaClient(t *testing.T, fingerprint string) *http.Client {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13,
		ServerName: workertls.ServerName(fingerprint), InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			digest := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(digest[:]) != fingerprint {
				return errors.New("certificate pin mismatch")
			}
			return nil
		}}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func mediaSpec(t *testing.T, workloadID, sessionID string) domain.Spec {
	t.Helper()
	expiresAt := time.Now().Add(time.Minute).UTC()
	payload, err := json.Marshal(contracts.RoomWorkerSpec[contracts.MediaUnitDetails]{
		Schema: contracts.RoomWorkloadSchema,
		Identity: contracts.RoomWorkloadIdentity{WorkloadID: workloadID, Kind: domain.KindRoomMedia,
			RoomID: "room", ChannelID: "channel", SourceMemberID: "source", TargetSnapshot: 1,
			AuthorizationEpoch: 1, PlanEpoch: 1, UnitID: workloadID + "/unit", Epoch: 1, Attempt: 1, ExpiresAt: expiresAt},
		Details: contracts.MediaUnitDetails{SessionID: sessionID, Service: "publish",
			Profile: contracts.RoomMediaWebRTCWorkerProfile,
			Tracks:  []contracts.MediaTrack{{TrackID: "video-main", Kind: "video"}}, Layers: []contracts.MediaLayer{},
			Protection: contracts.MediaProtection{Scheme: contracts.RoomMediaProtectionSchemeV1,
				KeyScope: contracts.RoomMediaProtectionChannel, Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return domain.Spec{WorkloadID: workloadID, AttemptID: "attempt", Kind: domain.KindRoomMedia, Payload: payload,
		Identity: domain.Identity{WorkerID: "worker", NodeID: "node"}}
}
