package sfu

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

var ufragLine = regexp.MustCompile(`a=ice-ufrag:(\S+)`)

func ufragIn(sdp string) string {
	if match := ufragLine.FindStringSubmatch(sdp); match != nil {
		return match[1]
	}
	return ""
}

func restartOffer(t *testing.T, pc *webrtc.PeerConnection) string {
	t.Helper()
	offer, err := pc.CreateOffer(&webrtc.OfferOptions{ICERestart: true})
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

func clientFragment(sdp string) string {
	var out strings.Builder
	seen := map[string]bool{}
	for _, line := range strings.Split(sdp, "\r\n") {
		if (strings.HasPrefix(line, "a=ice-ufrag:") || strings.HasPrefix(line, "a=ice-pwd:")) && !seen[line[:10]] {
			seen[line[:10]] = true
			out.WriteString(line + "\r\n")
		}
	}
	out.WriteString("m=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:0\r\n")
	for _, line := range strings.Split(sdp, "\r\n") {
		if strings.HasPrefix(line, "a=candidate:") {
			out.WriteString(line + "\r\n")
		}
	}
	return out.String()
}

func (h *rtcHarness) patch(location, token, ifMatch, fragment string) (int, http.Header, string) {
	h.t.Helper()
	request, _ := http.NewRequest(http.MethodPatch, h.server.URL+location, strings.NewReader(fragment))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", fragContentType)
	if ifMatch != "" {
		request.Header.Set("If-Match", ifMatch)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(body)
}

func applyRestartAnswer(t *testing.T, pc *webrtc.PeerConnection, fragment string) {
	t.Helper()
	answer := replaceICECredentials(pc.RemoteDescription().SDP, ufragIn(fragment),
		regexp.MustCompile(`a=ice-pwd:(\S+)`).FindStringSubmatch(fragment)[1])
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
}

func mediaFlowsAfter(t *testing.T, h *rtcHarness, publisher, receiver *rtcClient) {
	t.Helper()
	node := h.lookup("whip", publisher.whip).peer()
	if got, want := ufragIn(node.RemoteDescription().SDP), ufragIn(publisher.pub.LocalDescription().SDP); got != want {
		t.Fatalf("node runs client ufrag %q, the client %q", got, want)
	}
	if got, want := ufragIn(publisher.pub.RemoteDescription().SDP), ufragIn(node.LocalDescription().SDP); got != want {
		t.Fatalf("client runs node ufrag %q, the node %q", got, want)
	}
	before := receiver.received.Load()
	waitFor(t, "media after the ICE restart", 15*time.Second, func() bool {
		return publisher.pub.ICEConnectionState() == webrtc.ICEConnectionStateConnected && receiver.received.Load() > before+100
	})
}

func TestTrickleOfARestartOfferIsNotTheRestart(t *testing.T) {
	h, a, b := twoInACall(t, 30*time.Second)
	id := a.whip[strings.LastIndex(a.whip, "/")+1:]
	etag := resourceETag(id)
	offer := restartOffer(t, a.pub)
	fragment := clientFragment(offer)

	status, _, body := h.patch(a.whip, a.token, etag, fragment)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("trickle with the restart's credentials: %d %s, want 422", status, body)
	}
	if got := ufragIn(h.lookup("whip", a.whip).remoteSDP()); got == ufragIn(offer) {
		t.Fatal("the node restarted ICE on a trickle")
	}

	status, header, answer := h.patch(a.whip, a.token, "*", fragment)
	if status != http.StatusOK || ufragIn(answer) == "" {
		t.Fatalf("restart: %d %s", status, answer)
	}
	if header.Get("ETag") != etag {
		t.Fatalf("restart ETag %q, want %q", header.Get("ETag"), etag)
	}
	applyRestartAnswer(t, a.pub, answer)
	mediaFlowsAfter(t, h, a, b)
}

func TestRestartAfterARacingTrickleGetsTheSameAnswer(t *testing.T) {
	h, a, b := twoInACall(t, 30*time.Second)
	offer := restartOffer(t, a.pub)
	fragment := clientFragment(offer)

	status, _, first := h.patch(a.whip, a.token, "", fragment)
	if status != http.StatusOK {
		t.Fatalf("pre-S58 trickle with new credentials: %d %s, want the restart's 200", status, first)
	}
	status, _, again := h.patch(a.whip, a.token, `"*"`, fragment)
	if status != http.StatusOK {
		t.Fatalf("restart after the racing trickle: %d %s, want 200", status, again)
	}
	if ufragIn(again) != ufragIn(first) {
		t.Fatalf("the repeated restart answered ufrag %q, the first %q", ufragIn(again), ufragIn(first))
	}
	applyRestartAnswer(t, a.pub, again)
	mediaFlowsAfter(t, h, a, b)
}

func TestTrickleOfTheRunningSessionIsATrickle(t *testing.T) {
	h, a, _ := twoInACall(t, 30*time.Second)
	id := a.whip[strings.LastIndex(a.whip, "/")+1:]
	status, _, body := h.patch(a.whip, a.token, resourceETag(id), clientFragment(a.pub.LocalDescription().SDP))
	if status != http.StatusNoContent {
		t.Fatalf("trickle: %d %s, want 204", status, body)
	}
}

func TestOffersAnswerWithTheResourceETag(t *testing.T) {
	h := newRTCHarness(t, time.Second)
	c := h.join("guest-etag")
	t.Cleanup(func() {
		close(c.stop)
		_ = c.pub.Close()
		_ = c.sub.Close()
	})
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.CreateDataChannel("beam.events.v1", nil); err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodPost, h.server.URL+"/v1/rtc/msn_test/whep", strings.NewReader(offerOf(t, pc)))
	request.Header.Set("Authorization", "Bearer "+h.token("guest-etag-2"))
	request.Header.Set("Content-Type", "application/sdp")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	location := response.Header.Get("Location")
	if response.StatusCode != http.StatusCreated || response.Header.Get("ETag") != resourceETag(location[strings.LastIndex(location, "/")+1:]) {
		t.Fatalf("WHEP answer %d, ETag %q, Location %q", response.StatusCode, response.Header.Get("ETag"), location)
	}
}

func TestConcurrentRestartsOfAResourceAgree(t *testing.T) {
	h, a, b := twoInACall(t, 30*time.Second)
	for round := 0; round < 8; round++ {
		fragment := clientFragment(restartOffer(t, a.pub))
		type result struct {
			ifMatch string
			status  int
			body    string
		}
		results := make(chan result, 2)
		for _, ifMatch := range []string{"", "*"} {
			go func(ifMatch string) {
				request, _ := http.NewRequest(http.MethodPatch, h.server.URL+a.whip, strings.NewReader(fragment))
				request.Header.Set("Authorization", "Bearer "+a.token)
				request.Header.Set("Content-Type", fragContentType)
				if ifMatch != "" {
					request.Header.Set("If-Match", ifMatch)
				}
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					results <- result{ifMatch: ifMatch, status: -1, body: err.Error()}
					return
				}
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				results <- result{ifMatch: ifMatch, status: response.StatusCode, body: string(body)}
			}(ifMatch)
		}
		byIfMatch := map[string]result{}
		for range 2 {
			item := <-results
			byIfMatch[item.ifMatch] = item
		}
		star, bare := byIfMatch["*"], byIfMatch[""]
		if star.status != http.StatusOK {
			t.Fatalf("round %d: If-Match * restart answered %d %.200q", round, star.status, star.body)
		}
		if bare.status != http.StatusOK && bare.status != http.StatusNoContent {
			t.Fatalf("round %d: restart without If-Match answered %d %.200q", round, bare.status, bare.body)
		}
		if bare.status == http.StatusOK && ufragIn(bare.body) != ufragIn(star.body) {
			t.Fatalf("round %d: node ufrags %q and %q differ", round, ufragIn(bare.body), ufragIn(star.body))
		}
		if node := ufragIn(h.lookup("whip", a.whip).peer().LocalDescription().SDP); node != ufragIn(star.body) {
			t.Fatalf("round %d: the node runs %q, answered %q", round, node, ufragIn(star.body))
		}
		applyRestartAnswer(t, a.pub, star.body)
	}
	mediaFlowsAfter(t, h, a, b)
}
