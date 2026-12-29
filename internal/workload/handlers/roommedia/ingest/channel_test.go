package ingest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

const (
	testProject   = "mprj_test0000000000000000000000"
	testManagedID = "mk-test0000000000000000000000"
	testChannel   = "mch_0123456789abcdefghijklmnop"
	testSession   = "msn_chan0000000000000000000001"
	testOldSess   = "msn_chan0000000000000000000000"
	channelKeyID  = "msk_channel0000000000000000000"
	sessionKeyID  = "msk_session0000000000000000000"

	minimalSDP = "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
)

var (
	channelKey = "bsk_" + strings.Repeat("c", 43)
	sessionKey = "bsk_" + strings.Repeat("s", 43)
)

type testSigner struct{}

func (testSigner) Sign(string, []byte) mc.SignedEnvelope { return mc.SignedEnvelope{} }
func (testSigner) NodeKey() string                       { return "" }

func digest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

type fixture struct {
	private ed25519.PrivateKey

	run string

	events *eventLog
	usage  *usageLog
}

type eventLog struct {
	mu     sync.Mutex
	bodies []any
	added  chan struct{}
}

func (l *eventLog) add(body any) {
	l.mu.Lock()
	l.bodies = append(l.bodies, body)
	l.mu.Unlock()
	select {
	case l.added <- struct{}{}:
	default:
	}
}

func (l *eventLog) wait(t *testing.T, timeout time.Duration, match func(any) bool) any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		l.mu.Lock()
		for _, body := range l.bodies {
			if match(body) {
				l.mu.Unlock()
				return body
			}
		}
		l.mu.Unlock()
		select {
		case <-l.added:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("no matching session event within %v", timeout)
		}
	}
}

type usageLog struct {
	mu        sync.Mutex
	messages  []mc.UsageReportMessage
	keys      map[string]ed25519.PublicKey
	reporters map[string]*usage.Reporter
}

func (l *usageLog) connections(t *testing.T, nodeID string) []mc.UsageConnection {
	t.Helper()
	l.mu.Lock()
	reporter := l.reporters[nodeID]
	l.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	reporter.Flush()
	l.mu.Lock()
	defer l.mu.Unlock()
	var rows []mc.UsageConnection
	for _, message := range l.messages {
		if message.NodeID != nodeID {
			continue
		}
		report, err := mc.DecodeUsageReport(message.Report, l.keys[nodeID])
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, report.Connections...)
	}
	return rows
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{private: private, run: broadcast.RandomID(8), events: &eventLog{added: make(chan struct{}, 1)}, usage: &usageLog{keys: map[string]ed25519.PublicKey{},
		reporters: map[string]*usage.Reporter{}}}
}

func (f *fixture) role(t *testing.T, session, nodeID, state string, epoch int64) *Role {
	t.Helper()
	channel := testChannel
	topology := &mc.Topology{SchemaVersion: "media-topology/v1", SessionID: session, ProjectID: mcString(testProject),
		DeliveryProfile: "broadcast", Epoch: epoch, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(),
		Tokens: mc.TopologyTokens{Audience: mc.DefaultTokenAudience,
			Keys: []mc.TokenKey{{KeyID: testManagedID, PublicKey: mc.B64URL(f.private.Public().(ed25519.PublicKey))}}},
		Nodes: []mc.TopologyNode{{NodeID: nodeID, Role: mc.RoleIngest, State: state}},
		Ingest: &mc.TopologyIngest{Protocols: []string{ProtocolWHIP, ProtocolRTMP, ProtocolSRT}, ChannelID: &channel,
			StreamKeys: []mc.TopologyStreamKey{{KeyID: channelKeyID, SHA256: digest(channelKey), Channel: true},
				{KeyID: sessionKeyID, SHA256: digest(sessionKey)}}}}
	spec := &broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-" + nodeID, Epoch: 1, Attempt: 1},
		Details: broadcast.Details{SessionID: session, NodeID: nodeID, Role: mc.RoleIngest}, Topology: topology}
	node, err := broadcast.NewNode(spec, "worker-ingest-1", testSigner{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	nodeKey, err := usage.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-" + nodeID, SessionID: session, NodeID: nodeID, WorkerID: "worker-ingest-1",
		Role: mc.RoleIngest, Period: time.Hour, Sink: func(message mc.UsageReportMessage) error {
			f.usage.mu.Lock()
			f.usage.messages = append(f.usage.messages, message)
			f.usage.mu.Unlock()
			return nil
		}}, nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	f.usage.mu.Lock()
	f.usage.keys[nodeID] = nodeKey.Public().(ed25519.PublicKey)
	f.usage.mu.Unlock()
	env := &broadcast.Env{Node: node, Usage: broadcast.NewUsage(reporter), Emitter: broadcast.NewEmitter(f.events.add), Hooks: broadcast.Hooks{
		URL:      func(path string) (string, error) { return "https://worker-ingest-1.edge.example.test" + path, nil },
		Hostname: func() *string { return mcString("worker-ingest-1.edge.example.test") }}}
	role := &Role{env: env, node: node, hub: NewHub(0), publishers: map[*Publisher]*publisherState{}, superseded: make(chan struct{})}
	var release func()
	role.grants, release = grantNonces(nodeID)
	t.Cleanup(release)
	f.usage.mu.Lock()
	f.usage.reporters[nodeID] = reporter
	f.usage.mu.Unlock()
	whip, err := newWHIPServer(role)
	if err != nil {
		t.Fatal(err)
	}
	role.whip = whip
	return role
}

func mcString(value string) *string { return &value }

func (f *fixture) nonce(label string) string { return label + "-" + f.run }

func (f *fixture) grant(t *testing.T, session, keyID, nodeID, nonce string) string {
	t.Helper()
	claims := mc.IngestGrantClaims(mc.DefaultTokenAudience, testManagedID, testProject, session, keyID, nodeID, time.Now().Unix(), f.nonce(nonce))
	token, err := mc.MintToken(claims, f.private)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (f *fixture) publishToken(t *testing.T, session string) string {
	t.Helper()
	now := time.Now().Unix()
	token, err := mc.MintToken(mc.TokenClaims{Audience: mc.DefaultTokenAudience, KeyID: testManagedID, Project: testProject, Session: session,
		Role: mc.RolePublish, Identity: "user-1", IssuedAt: now, Expires: now + 600, Nonce: "nonce-publish-000001"}, f.private)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func post(role *Role, query url.Values, bearer string, body io.Reader) *httptest.ResponseRecorder {
	target := "/v1/ingest/" + role.node.SessionID + "/whip"
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request := httptest.NewRequest(http.MethodPost, target, body)
	request.Header.Set("Content-Type", "application/sdp")
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	recorder := httptest.NewRecorder()
	role.whip.ServeHTTP(recorder, request)
	return recorder
}

func errorCode(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var body mc.APIError
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %q: %v", recorder.Body.String(), err)
	}
	return body.Error
}

func expect(t *testing.T, name string, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("%s: status %d (%s), want %d %s", name, recorder.Code, recorder.Body.String(), status, code)
	}
	if code != "" {
		if got := errorCode(t, recorder); got != code {
			t.Fatalf("%s: error %q, want %q", name, got, code)
		}
	}
}

type spentProbe struct {
	nonces  *mc.IngestGrantNonces
	nonce   string
	checked bool
	spent   bool
	reader  io.Reader
}

func (p *spentProbe) Read(buffer []byte) (int, error) {
	if !p.checked {
		p.checked = true
		now := time.Now().Unix()
		p.spent = p.nonces.Use(p.nonce, now+60, now) == "used"
	}
	return p.reader.Read(buffer)
}

func TestGrantIsSpentBeforeTheOfferAndStaysSpentWhenItFails(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	nonce := "grant-nonce-0000000000000001"
	grant := f.grant(t, testSession, channelKeyID, "n-ingest-1", nonce)
	probe := &spentProbe{nonces: role.grants, nonce: f.nonce(nonce), reader: strings.NewReader("not an SDP offer")}
	recorder := post(role, url.Values{"grant": {grant}}, "", probe)
	expect(t, "grant with a malformed offer", recorder, http.StatusBadRequest, "invalid_request")
	if !probe.checked || !probe.spent {
		t.Fatalf("the offer was read before the grant was spent (read %v, spent %v)", probe.checked, probe.spent)
	}
	recorder = post(role, url.Values{"grant": {grant}}, "", strings.NewReader(minimalSDP))
	expect(t, "the same grant again", recorder, http.StatusUnauthorized, mc.ErrGrantUsed)
}

func TestGrantRefusals(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	for _, test := range []struct {
		name   string
		grant  string
		status int
		code   string
	}{
		{"grant bound to another node", f.grant(t, testSession, channelKeyID, "n-ingest-2", "grant-nonce-0000000000000010"),
			http.StatusUnauthorized, mc.ErrGrantInvalid},
		{"grant naming a key the view does not list", f.grant(t, testSession, "msk_revoked0000000000000000000", "n-ingest-1",
			"grant-nonce-0000000000000011"), http.StatusUnauthorized, mc.ErrGrantInvalid},
		{"grant of another session", f.grant(t, testOldSess, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000012"),
			http.StatusUnauthorized, mc.ErrTokenSessionMismatch},
		{"publish token in ?grant=", f.publishToken(t, testSession), http.StatusUnauthorized, mc.ErrGrantInvalid},
		{"not a token", "bmt1.garbage", http.StatusUnauthorized, mc.ErrTokenMalformed},
	} {
		expect(t, test.name, post(role, url.Values{"grant": {test.grant}}, "", strings.NewReader(minimalSDP)), test.status, test.code)
	}
	twice := url.Values{"grant": {f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000013"), "x"}}
	expect(t, "grant given twice", post(role, twice, "", strings.NewReader(minimalSDP)), http.StatusBadRequest, "invalid_request")
}

func TestGrantMemoryFullIsRateLimited(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	role.grants = mc.NewIngestGrantNonces(1)
	first := f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000020")
	expect(t, "first grant, bad offer", post(role, url.Values{"grant": {first}}, "", strings.NewReader("not an SDP offer")), http.StatusBadRequest, "invalid_request")
	second := f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000021")
	expect(t, "second grant, memory full", post(role, url.Values{"grant": {second}}, "", strings.NewReader("not an SDP offer")),
		http.StatusTooManyRequests, mc.ErrGrantRateLimited)
}

func TestGrantWinsOverAnAuthorizationHeader(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	for i, bearer := range []string{channelKey, "bsk_revoked0000000000000000000000000000000000", "not a credential"} {
		nonce := fmt.Sprintf("grant-nonce-000000000000003%d", i)
		grant := f.grant(t, testSession, channelKeyID, "n-ingest-1", nonce)
		probe := &spentProbe{nonces: role.grants, nonce: f.nonce(nonce), reader: strings.NewReader("not an SDP offer")}
		recorder := post(role, url.Values{"grant": {grant}}, bearer, probe)

		expect(t, "grant with Bearer "+bearer, recorder, http.StatusBadRequest, "invalid_request")
		if !probe.checked || !probe.spent {
			t.Fatalf("Bearer %q: the grant was not the credential (offer read %v, grant spent %v)", bearer, probe.checked, probe.spent)
		}
		if strings.Contains(recorder.Body.String(), bearer) || strings.Contains(fmt.Sprint(recorder.Header()), bearer) {
			t.Fatalf("the Bearer value is echoed: %q %v", recorder.Body.String(), recorder.Header())
		}
	}

	used := f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000030")
	expect(t, "spent grant with a session key Bearer", post(role, url.Values{"grant": {used}}, sessionKey, strings.NewReader(minimalSDP)),
		http.StatusUnauthorized, mc.ErrGrantUsed)
}

type readProbe struct {
	read   bool
	reader io.Reader
}

func (p *readProbe) Read(buffer []byte) (int, error) {
	p.read = true
	return p.reader.Read(buffer)
}

func TestBadGrantWithAValidSessionKeyFailsClosed(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	valid := f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000050")

	at := len(valid) - 10
	replacement := "A"
	if valid[at] == 'A' {
		replacement = "B"
	}
	forged := valid[:at] + replacement + valid[at+1:]
	for _, test := range []struct{ name, grant string }{{"forged grant", forged}, {"empty grant", ""}} {
		probe := &readProbe{reader: strings.NewReader(minimalSDP)}
		recorder := post(role, url.Values{"grant": {test.grant}}, sessionKey, probe)
		if recorder.Code != http.StatusUnauthorized || !strings.HasPrefix(errorCode(t, recorder), "token_") {
			t.Fatalf("%s with a session key Bearer: %d %s, want 401 token_*", test.name, recorder.Code, recorder.Body.String())
		}
		if probe.read {
			t.Fatalf("%s: the offer was read", test.name)
		}
	}

	now := time.Now().Unix()
	if role.grants.Use(f.nonce("grant-nonce-0000000000000050"), now+60, now) != "ok" {
		t.Fatal("a forged copy spent the grant's nonce")
	}
}

func TestChannelKeyAsBearerNeedsAGrant(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	expect(t, "WHIP POST with a channel key", post(role, nil, channelKey, strings.NewReader(minimalSDP)), http.StatusUnauthorized, mc.ErrGrantRequired)
	ice := func(bearer string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/v1/ingest/"+testSession+"/ice?grant=ignored", nil)
		request.Header.Set("Authorization", "Bearer "+bearer)
		recorder := httptest.NewRecorder()
		role.whip.ServeHTTP(recorder, request)
		return recorder
	}
	expect(t, "ICE with a channel key", ice(channelKey), http.StatusUnauthorized, mc.ErrGrantRequired)
	expect(t, "ICE with a grant as Bearer", ice(f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000040")),
		http.StatusUnauthorized, mc.ErrTokenGrantOnly)
	expect(t, "WHIP POST with a grant as Bearer", post(role, nil, f.grant(t, testSession, channelKeyID, "n-ingest-1", "grant-nonce-0000000000000041"),
		strings.NewReader(minimalSDP)), http.StatusUnauthorized, mc.ErrTokenGrantOnly)
	expect(t, "ICE with a session key", ice(sessionKey), http.StatusOK, "")
}

func TestResourceLocationIsAbsolute(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-1", "active", 2)
	want := "https://worker-ingest-1.edge.example.test/v1/ingest/" + testSession + "/whip/w_abc"
	if got := role.whip.resourceLocation("w_abc"); got != want {
		t.Fatalf("Location %q, want %q", got, want)
	}
}

func register(t *testing.T, roles ...*Role) {
	t.Helper()
	active.Lock()
	saved := active.bySession
	active.bySession = map[string]*Role{}
	for _, role := range roles {
		active.bySession[role.node.SessionID+"/"+role.node.NodeID] = role
	}
	active.Unlock()
	t.Cleanup(func() {
		active.Lock()
		active.bySession = saved
		active.Unlock()
	})
}

func TestRouteKeyPicksTheNewestActiveNode(t *testing.T) {
	f := newFixture(t)
	draining := f.role(t, testOldSess, "n-ingest-old", "draining", 5)
	current := f.role(t, testSession, "n-ingest-new", "active", 2)
	register(t, draining, current)
	for _, target := range []string{testChannel, ""} {
		route, matched := routeKey(target, channelKey)
		if !matched || route.role != current || route.keyID != channelKeyID || route.keySHA != digest(channelKey) {
			t.Fatalf("target %q: route %+v matched %v, want the channel's active session node", target, route, matched)
		}
	}
	if route, matched := routeKey(testOldSess, channelKey); route.role != nil || !matched {
		t.Fatalf("r= the draining session: route %+v matched %v, want none taking it but matched", route, matched)
	}
	if route, matched := routeKey("mch_zzzzzzzzzzzzzzzzzzzzzzzzzz", channelKey); route.role != nil || matched {
		t.Fatalf("r= another channel: route %+v matched %v, want no match", route, matched)
	}
	if route, matched := routeKey(testChannel, "bsk_unknown"); route.role != nil || matched {
		t.Fatalf("malformed key: route %+v matched %v", route, matched)
	}
}

func TestRouteKeyAcrossSessionsPrefersTheLaterStart(t *testing.T) {
	f := newFixture(t)
	older := f.role(t, testOldSess, "n-ingest-old", "active", 7)
	newer := f.role(t, testSession, "n-ingest-new", "active", 1)
	older.node.StartedAt = time.Now().Add(-time.Minute)
	newer.node.StartedAt = time.Now()
	register(t, older, newer)
	if route, _ := routeKey(testChannel, channelKey); route.role != newer {
		t.Fatalf("two active sessions of the channel: route to %v, want the later session", route.role.node.NodeID)
	}
	if route, _ := routeKey(testOldSess, sessionKey); route.role != older {
		t.Fatalf("r= a session id: route to %v, want that session's node", route.role.node.NodeID)
	}
}

func TestRouteKeyWithinASessionPrefersTheNewerTopology(t *testing.T) {
	f := newFixture(t)
	replacement := f.role(t, testSession, "n-ingest-b", "active", 4)
	stale := f.role(t, testSession, "n-ingest-a", "active", 3)
	replacement.node.StartedAt = time.Now().Add(-time.Minute)
	stale.node.StartedAt = time.Now()
	register(t, replacement, stale)
	if route, _ := routeKey(testSession, channelKey); route.role != replacement {
		t.Fatalf("two nodes of one session: route to %v, want the higher epoch", route.role.node.NodeID)
	}
}

func TestGrantPublishesAsTheChannelKeyAndRevocationClosesIt(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-ok", "active", 2)
	offerer, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer offerer.Close()
	video, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}, "video", "encoder")
	if err != nil {
		t.Fatal(err)
	}
	audio, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "encoder")
	if err != nil {
		t.Fatal(err)
	}
	for _, track := range []webrtc.TrackLocal{video, audio} {
		if _, err := offerer.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, err := offerer.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(offerer)
	if err := offerer.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	grant := f.grant(t, testSession, channelKeyID, "n-ingest-ok", "grant-nonce-0000000000000050")
	recorder := post(role, url.Values{"grant": {grant}}, "", strings.NewReader(offerer.LocalDescription().SDP))
	expect(t, "WHIP POST with a grant and a real offer", recorder, http.StatusCreated, "")
	location := recorder.Header().Get("Location")
	prefix := "https://worker-ingest-1.edge.example.test/v1/ingest/" + testSession + "/whip/w_"
	if !strings.HasPrefix(location, prefix) || strings.Contains(location, "grant") || strings.Contains(location, "?") {
		t.Fatalf("Location %q, want an absolute resource URL %s… without the grant", location, prefix)
	}
	connected := f.events.wait(t, 5*time.Second, func(body any) bool {
		_, ok := body.(mc.IngestConnectedBody)
		return ok
	}).(mc.IngestConnectedBody)
	if connected.StreamKeyID == nil || *connected.StreamKeyID != channelKeyID || connected.TokenNonce != nil || connected.Protocol != ProtocolWHIP {
		t.Fatalf("ingest_connected %+v, want stream_key_id %s and token_nonce null", connected, channelKeyID)
	}

	next := *role.node.Topology()
	ingest := *next.Ingest
	ingest.StreamKeys = []mc.TopologyStreamKey{{KeyID: sessionKeyID, SHA256: digest(sessionKey)}}
	next.Ingest, next.Revision, next.View = &ingest, next.Revision+1, &mc.TopologyView{NodeID: "n-ingest-ok"}
	if !role.node.Apply(&next) {
		t.Fatal("the view without the channel key was not applied")
	}
	role.enforce()
	disconnected := f.events.wait(t, 5*time.Second, func(body any) bool {
		_, ok := body.(mc.IngestDisconnectedBody)
		return ok
	}).(mc.IngestDisconnectedBody)
	if disconnected.Reason != "revoked" || disconnected.StreamKeyID == nil || *disconnected.StreamKeyID != channelKeyID {
		t.Fatalf("ingest_disconnected %+v, want reason revoked for %s", disconnected, channelKeyID)
	}
	rows := f.usage.connections(t, "n-ingest-ok")
	if len(rows) != 1 || rows[0].Identity == nil || *rows[0].Identity != "stream_key:"+channelKeyID || rows[0].TokenNonce != nil ||
		rows[0].Transport != broadcast.TransportWHIP || rows[0].Direction != broadcast.DirectionIngress {
		t.Fatalf("usage connections %+v, want one whip ingress connection of stream_key:%s with token_nonce null", rows, channelKeyID)
	}
}

func TestPublisherRevokedDuringSetupIsStopped(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-setup", "active", 2)
	tracks := []TrackInfo{{Codec: CodecOpus, OpusChannels: 2}}
	var closed []string
	closer := func(reason string) { closed = append(closed, reason) }
	gone := digest("bsk_" + strings.Repeat("g", 43))
	publisher, started := role.startPublisher(ProtocolRTMP, "msk_gone0000000000000000000000", gone, admission{}, closer, tracks, nil)
	if started || publisher.Reason() != "revoked" || len(closed) != 1 {
		t.Fatalf("key gone from the view: started %v reason %q closed %v, want stopped revoked", started, publisher.Reason(), closed)
	}
	role.endPublisher(publisher, nil)
	now := time.Now().Unix()
	next := *role.node.Topology()
	next.Tokens.Deny = mc.TokenDenyList{Nonces: []mc.TokenDenyNonce{{Nonce: "nonce-denied-00000001", Expires: now + 600}}}
	next.Revision, next.View = next.Revision+1, &mc.TopologyView{NodeID: "n-ingest-setup"}
	if !role.node.Apply(&next) {
		t.Fatal("view not applied")
	}
	publisher, started = role.startPublisher(ProtocolWHIP, "", "", admission{nonce: mcString("nonce-denied-00000001"), identity: mcString("user-1")}, closer, tracks, nil)
	if started || publisher.Reason() != "revoked" {
		t.Fatalf("token denied: started %v reason %q, want stopped revoked", started, publisher.Reason())
	}
	role.endPublisher(publisher, nil)
	publisher, started = role.startPublisher(ProtocolRTMP, sessionKeyID, digest(sessionKey), admission{}, closer, tracks, nil)
	if !started || publisher.Reason() != "" {
		t.Fatalf("listed key: started %v reason %q, want attached", started, publisher.Reason())
	}
	role.endPublisher(publisher, nil)
}

func TestGrantMemorySurvivesARunOfTheSameNode(t *testing.T) {
	f := newFixture(t)
	first := f.role(t, testSession, "n-ingest-again", "active", 2)
	grant := f.grant(t, testSession, channelKeyID, "n-ingest-again", "grant-nonce-0000000000000060")
	expect(t, "first run", post(first, url.Values{"grant": {grant}}, "", strings.NewReader("not an SDP offer")), http.StatusBadRequest, "invalid_request")
	second := f.role(t, testSession, "n-ingest-again", "active", 2)
	expect(t, "second run, same grant", post(second, url.Values{"grant": {grant}}, "", strings.NewReader(minimalSDP)), http.StatusUnauthorized, mc.ErrGrantUsed)

	saved := grantMemoryRetention
	grantMemoryRetention = 10 * time.Millisecond
	defer func() { grantMemoryRetention = saved }()
	nonces, release := grantNonces("n-ingest-retention")
	again, releaseAgain := grantNonces("n-ingest-retention")
	if again != nonces {
		t.Fatal("two runs of one node id got different memories")
	}
	release()
	releaseAgain()
	time.Sleep(50 * time.Millisecond)
	fresh, releaseFresh := grantNonces("n-ingest-retention")
	defer releaseFresh()
	if fresh == nonces {
		t.Fatal("the memory outlived its retention after the last run ended")
	}
}
