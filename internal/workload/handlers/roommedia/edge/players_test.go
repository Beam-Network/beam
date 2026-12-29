package edge

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

const (
	testSession = "msn_players"
	testProject = "mprj_players"
	testMaster  = "#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080,CODECS=\"avc1.64002a\"\n1080p/playlist.m3u8\n"
	testMedia   = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init_0123456789abcdef.mp4\"\n#EXT-X-PART:DURATION=0.5,URI=\"seg_1.0.m4s\"\n" +
		"#EXTINF:4.00000,\nseg_1.m4s\n#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"seg_2.0.m4s\"\n#EXT-X-RENDITION-REPORT:URI=\"../720p/playlist.m3u8\",LAST-MSN=1\n"
)

type hlsFixture struct {
	t        testing.TB
	role     *Role
	tokens   ed25519.PrivateKey
	grants   ed25519.PrivateKey
	seal     *ecdh.PrivateKey
	secret   string
	v2       bool
	receipts bool
	stateDir string
	stop     func()
	clock    *testClock
	mu       sync.Mutex
	asked    []string
	reports  []mc.UsageReportV2
	reporter *usage.Reporter
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newHLSFixture(t testing.TB) *hlsFixture {
	t.Helper()
	f := &hlsFixture{t: t, v2: true, secret: strings.Repeat("ab", 32), clock: &testClock{now: time.Now().Truncate(time.Second)}}
	_, f.tokens, _ = ed25519.GenerateKey(rand.Reader)
	_, f.grants, _ = ed25519.GenerateKey(rand.Reader)
	f.seal, _ = ecdh.X25519().GenerateKey(rand.Reader)
	parent := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		f.mu.Lock()
		f.asked = append(f.asked, request.URL.RequestURI())
		f.mu.Unlock()
		switch path := request.URL.Path; {
		case strings.HasSuffix(path, "master.m3u8"):
			_, _ = io.WriteString(response, testMaster)
		case strings.HasSuffix(path, "playlist.m3u8"):
			_, _ = io.WriteString(response, testMedia)
		case strings.HasSuffix(path, "missing.m4s"):
			http.Error(response, "{}", http.StatusNotFound)
		default:
			_, _ = response.Write(make([]byte, 10_000))
		}
	}))
	t.Cleanup(parent.Close)
	project, packageNode := testProject, "package-1"
	topology := &mc.Topology{SchemaVersion: "media-topology/v1", SessionID: testSession, ProjectID: &project, DeliveryProfile: "broadcast",
		Epoch: 1, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(), View: &mc.TopologyView{NodeID: "edge-1"},
		Tokens: mc.TopologyTokens{Audience: mc.DefaultTokenAudience, Keys: []mc.TokenKey{{KeyID: "k1", PublicKey: mc.B64URL(f.tokens.Public().(ed25519.PublicKey))}}},
		Nodes: []mc.TopologyNode{{NodeID: "edge-1", Role: mc.RoleEdge, State: "active"},
			{NodeID: packageNode, Role: mc.RolePackage, State: "active", Endpoints: []mc.TopologyEndpoint{{Kind: "hls", URL: parent.URL + "/v1/hls/" + testSession}}}},
		Links: []mc.TopologyLink{{Parent: packageNode, Child: "edge-1"}},
		Ladder: &mc.TranscodeLadder{GOPMS: 2000, Video: []mc.VideoRendition{{RenditionID: "1080p", Codec: "h264", Width: 1920, Height: 1080, FPSMax: 30, BitrateBPS: 5_000_000},
			{RenditionID: "720p", Codec: "h264", Width: 1280, Height: 720, FPSMax: 30, BitrateBPS: 2_000_000}},
			Audio: []mc.AudioRendition{{RenditionID: "audio", Codec: "aac", BitrateBPS: 128_000, Channels: 2}}},
		Packaging: &mc.TopologyPackaging{SegmentMS: 4000, PartMS: 500, DVRWindowS: 60},
		Usage: &mc.UsageSettings{SealKeys: []mc.UsageSealKey{{KeyID: "usk-1", PublicKey: mc.B64URL(f.seal.PublicKey().Bytes())}},
			GrantKeys: []mc.ReceiptGrantKey{{KeyID: "rgk-1", PublicKey: mc.B64URL(f.grants.Public().(ed25519.PublicKey))}}}}
	f.stateDir = t.TempDir()
	f.role = f.newRole(topology, parent)
	return f
}

func (f *hlsFixture) newRole(topology *mc.Topology, parent *httptest.Server) *Role {
	f.t.Helper()
	if f.stop != nil {
		f.stop()
	}
	spec := &broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-edge-1", Epoch: 1, Attempt: 1},
		Details: broadcast.Details{SessionID: testSession, NodeID: "edge-1", Role: mc.RoleEdge, PlaybackSecret: &f.secret}, Topology: topology}
	key, _ := usage.NewKey()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-edge-1", SessionID: testSession, NodeID: "edge-1", WorkerID: "worker-edge-1",
		Role: mc.RoleEdge, Now: f.clock.Now, Features: func() (bool, bool) { return f.v2, f.receipts }, Sink: func(message mc.UsageReportMessage) error {
			report, err := mc.DecodeUsageReportV2(message.Report, key.Public().(ed25519.PublicKey))
			if err != nil {
				f.t.Fatal(err)
			}
			f.reports = append(f.reports, report)
			return nil
		}}, key)
	if err != nil {
		f.t.Fatal(err)
	}
	f.reporter = reporter
	node, err := broadcast.NewNode(spec, "worker-edge-1", reporter, time.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	env := &broadcast.Env{Node: node, Usage: broadcast.NewUsage(reporter), StateDir: f.stateDir, Config: broadcast.Config{UpstreamInsecure: true}}
	role := &Role{env: env, node: node, cache: newCache("", 0, 64<<20), ctx: context.Background(), flights: map[string]*flight{},
		maxPart: broadcast.MaxPartIndex(topology), timeout: 10 * time.Second, players: broadcast.NewPlayers(reporter, node, f.stateDir)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		role.players.Run(ctx)
		close(done)
	}()
	f.stop = sync.OnceFunc(func() {
		cancel()
		<-done
	})
	f.t.Cleanup(f.stop)
	return role
}

func (f *hlsFixture) restart() {
	f.role = f.newRole(f.role.node.Topology(), nil)
}

func (f *hlsFixture) token(nonce string) string {
	f.t.Helper()
	now := time.Now().Unix()
	token, err := mc.MintToken(mc.TokenClaims{Audience: mc.DefaultTokenAudience, KeyID: "k1", Project: testProject, Session: testSession,
		Role: mc.RoleSubscribe, Identity: "user-" + nonce, IssuedAt: now - 1, Expires: now + 600, Nonce: nonce}, f.tokens)
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

func (f *hlsFixture) get(path string) (int, string) {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/v1/hls/"+testSession+"/"+path, nil)
	request.RemoteAddr = "203.0.113.7:4000"
	request.Header.Set("User-Agent", "SamePlayer/1.0")
	recorder := httptest.NewRecorder()
	f.role.serve(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func objects(playlist string) []string {
	var list []string
	for _, line := range strings.Split(playlist, "\n") {
		if strings.HasPrefix(line, "seg_") {
			list = append(list, line)
		}
		if _, rest, ok := strings.Cut(line, "URI=\""); ok && !strings.Contains(line, "RENDITION-REPORT") {
			uri, _, _ := strings.Cut(rest, "\"")
			list = append(list, uri)
		}
	}
	return list
}

func (f *hlsFixture) join(nonce, extra string) string {
	f.t.Helper()
	status, master := f.get("master.m3u8?token=" + url.QueryEscape(f.token(nonce)) + extra)
	if status != http.StatusOK {
		f.t.Fatalf("multivariant: %d %s", status, master)
	}
	for _, line := range strings.Split(master, "\n") {
		if strings.HasPrefix(line, "1080p/") {
			return line
		}
	}
	f.t.Fatal(master)
	return ""
}

func (f *hlsFixture) upstream() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

func TestTagsLeaveTheCacheShared(t *testing.T) {
	run := func(v2 bool) ([]string, []string) {
		f := newHLSFixture(t)
		f.v2 = v2
		var bodies []string
		for _, nonce := range []string{"nonce-player-0001", "nonce-player-0002"} {
			status, playlist := f.get(f.join(nonce, ""))
			if status != http.StatusOK {
				t.Fatal(status, playlist)
			}
			bodies = append(bodies, playlist)
			for _, uri := range objects(playlist) {
				if status, body := f.get("1080p/" + uri); status != http.StatusOK || len(body) != 10_000 {
					t.Fatal(uri, status)
				}
			}
		}
		return bodies, f.upstream()
	}
	tagged, askedTagged := run(true)
	plain, askedPlain := run(false)
	if plain[0] != testMedia || plain[1] != testMedia {
		t.Fatal("a node that reports v1 tagged its playlists")
	}
	if fmt.Sprint(askedTagged) != fmt.Sprint(askedPlain) || len(askedTagged) != 6 {
		t.Fatalf("upstream requests changed with tags:\n%v\n%v", askedTagged, askedPlain)
	}
	for _, asked := range askedTagged {
		if strings.Contains(asked, "v=") || strings.Contains(asked, "pc=") || strings.Contains(asked, "token=") {
			t.Fatalf("a credential or tag reached the parent: %s", asked)
		}
	}
	secret, _ := mc.DecodeHex(strings.Repeat("ab", 32))
	for index, nonce := range []string{"nonce-player-0001", "nonce-player-0002"} {
		if tagged[index] != mc.TagMediaPlaylist(testMedia, mc.PlaybackTag(secret, nonce)) {
			t.Fatalf("player %s:\n%s", nonce, tagged[index])
		}
	}
}

func TestPlayersBehindOneAddress(t *testing.T) {
	f := newHLSFixture(t)
	playlists := map[string][]string{}
	want := map[string]int64{}
	for player := 0; player < 20; player++ {
		nonce := fmt.Sprintf("nonce-shared-ip-%04d", player)
		status, master := f.get("master.m3u8?token=" + url.QueryEscape(f.token(nonce)))
		if status != http.StatusOK {
			t.Fatal(status)
		}
		want[nonce] += int64(len(master))
		path := ""
		for _, line := range strings.Split(master, "\n") {
			if strings.HasPrefix(line, "1080p/") {
				path = line
			}
		}
		_, playlist := f.get(path)
		want[nonce] += int64(len(playlist))
		playlists[nonce] = objects(playlist)
	}

	for round := 0; round < 25; round++ {
		f.clock.Add(time.Second)
		for player := 0; player < 20; player++ {
			nonce := fmt.Sprintf("nonce-shared-ip-%04d", player)
			if round < 4+player {
				_, body := f.get("1080p/" + playlists[nonce][round%len(playlists[nonce])])
				want[nonce] += int64(len(body))
			}
		}
	}
	for nonce, bytes := range want {
		connection := f.role.players.Connection(nonce)
		if connection == nil {
			t.Fatal("no connection of", nonce)
		}
		connected, got := connection.Totals(f.clock.Now().UnixMilli())
		if got != bytes || connected < 4_000 {
			t.Fatalf("%s: %d bytes, %d ms; want %d bytes", nonce, got, connected, bytes)
		}
	}
	if connection := f.role.players.Anonymous(); connection != nil {
		_, bytes := connection.Totals(f.clock.Now().UnixMilli())
		t.Fatalf("%d anonymous bytes", bytes)
	}
}

func TestHLSRows(t *testing.T) {
	f := newHLSFixture(t)
	f.clock.now = time.Date(2026, 11, 25, 10, 5, 0, 0, time.UTC)
	f.role = f.newRole(f.role.node.Topology(), nil)
	type truth struct{ bytes, start, last, media int64 }
	truths := map[string]*truth{}
	playlists := map[string][]string{}
	paths := map[string]string{}
	for second := range 600 {
		for player := range 20 {
			nonce := fmt.Sprintf("nonce-hls-row-%06d", player)
			switch {
			case second == player:
				_, master := f.get("master.m3u8?token=" + url.QueryEscape(f.token(nonce)))
				for _, line := range strings.Split(master, "\n") {
					if strings.HasPrefix(line, "1080p/") {
						paths[nonce] = line
					}
				}
				truths[nonce] = &truth{start: f.clock.Now().UnixMilli(), bytes: int64(len(master))}
				_, playlist := f.get(paths[nonce])
				truths[nonce].bytes += int64(len(playlist))
				playlists[nonce] = objects(playlist)
			case second > player && (second-player)%4 == 0 && second < 580-10*player:
				_, body := f.get("1080p/" + playlists[nonce][2])
				truths[nonce].bytes += int64(len(body))

				_, playlist := f.get(paths[nonce])
				truths[nonce].bytes += int64(len(playlist))
			default:
				continue
			}
			truths[nonce].last = f.clock.Now().UnixMilli()
		}
		f.clock.Add(time.Second)
	}
	f.reporter.Flush()
	if len(f.reports) != 1 {
		t.Fatalf("%d reports", len(f.reports))
	}
	rows := 0
	for _, row := range f.reports[0].Connections {
		if row.ConnectionID == mc.AnonymousConnectionID {
			t.Fatalf("%d anonymous bytes", row.MediaBytes)
		}
		if row.Transport != "hls" {
			continue
		}
		rows++
		want := truths[*row.TokenNonce]
		connected := min(want.last+6_000, f.clock.Now().UnixMilli()) - want.start
		if diff := row.ConnectedMS - connected; max(diff, -diff)*50 > connected || row.MediaBytes != want.bytes || row.Proof == nil || *row.Kind != mc.KindHuman ||
			row.ClassMS.FHD != row.MediaMS || row.MediaMS < connected*95/100 {
			t.Fatalf("%s: %+v, want %d ms %d bytes", *row.TokenNonce, row, connected, want.bytes)
		}
	}
	if rows != 20 {
		t.Fatalf("%d rows", rows)
	}
}

func TestUnknownTagsAreAnonymous(t *testing.T) {
	f := newHLSFixture(t)
	_, playlist := f.get(f.join("nonce-player-0001", ""))
	uri := objects(playlist)[2]
	for index, path := range []string{"1080p/seg_1.m4s", "1080p/seg_1.m4s?v=AAAAAAAAAAAAAAAA", "1080p/" + uri + "&v=AAAAAAAAAAAAAAAA", "1080p/seg_1.m4s?v=short"} {
		if status, body := f.get(path); status != http.StatusOK || len(body) != 10_000 {
			t.Fatal(path, status)
		}
		connection := f.role.players.Anonymous()
		if connection == nil {
			t.Fatal("not anonymous:", path)
		}
		if connected, bytes := connection.Totals(f.clock.Now().UnixMilli()); bytes != int64(10_000*(index+1)) || connected != 0 {
			t.Fatalf("%s: %d bytes, %d ms", path, bytes, connected)
		}
	}
}

func TestTagsSurviveARestart(t *testing.T) {
	f := newHLSFixture(t)
	path := f.join("nonce-player-0001", "")
	_, playlist := f.get(path)
	f.clock.Add(2 * time.Second)
	f.restart()
	if status, _ := f.get("1080p/" + objects(playlist)[2]); status != http.StatusOK {
		t.Fatal(status)
	}
	connection := f.role.players.Connection("nonce-player-0001")
	if connection == nil || f.role.players.Anonymous() != nil {
		t.Fatal("the tag was lost with the process")
	}
	if connection.Proof() != nil {
		t.Fatal("a proof without a credential checked")
	}
	if status, _ := f.get(path); status != http.StatusOK {
		t.Fatal("playback credential refused after a restart")
	}
	if f.role.players.Connection("nonce-player-0001") != connection {
		t.Fatal("another connection for the player's own credential")
	}

	f.clock.Add(25 * time.Hour)
	f.get("1080p/" + objects(playlist)[2])
	if f.role.players.Anonymous() == nil {
		t.Fatal("a tag older than a playback credential was known")
	}
	f.restart()
	f.get("1080p/" + objects(playlist)[2])
	if f.role.players.Connection("nonce-player-0001") != nil || f.role.players.Anonymous() == nil {
		t.Fatal("a tag older than a playback credential was known")
	}
}

func TestProofOfAPlayer(t *testing.T) {
	var logs strings.Builder
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	f := newHLSFixture(t)
	f.join("nonce-player-0001", "")
	connection := f.role.players.Connection("nonce-player-0001")
	proof := connection.Proof()
	if proof == nil || proof.Type != mc.ProofSealedToken || proof.VerifiedMS != f.clock.Now().UnixMilli() {
		t.Fatalf("proof %+v", proof)
	}
	binding := mc.ProofBinding{SessionID: testSession, NodeID: "edge-1", WorkloadID: "wl-edge-1", ConnectionID: connection.ID(), TokenNonce: "nonce-player-0001"}
	token, err := mc.OpenSealedToken(*proof, f.seal.Bytes(), binding)
	if err != nil || !strings.HasPrefix(token, "bmt1.") {
		t.Fatal(err)
	}
	binding.ConnectionID = "c_AAAAAAAAAAAAAAAAAAAAAA"
	if _, err := mc.OpenSealedToken(*proof, f.seal.Bytes(), binding); err == nil {
		t.Fatal("the proof opens for another connection")
	}
	files, _ := os.ReadDir(f.stateDir)
	for _, file := range files {
		data, _ := os.ReadFile(f.stateDir + "/" + file.Name())
		if strings.Contains(string(data), "bmt1.") || strings.Contains(string(data), "bpc1.") {
			t.Fatal("a credential on disk")
		}
	}
	if strings.Contains(logs.String(), "bmt1.") || strings.Contains(logs.String(), "nonce-player") {
		t.Fatal("a credential in the logs")
	}

	view := *f.role.node.Topology()
	view.Revision, view.Usage = 2, nil
	if !f.role.node.Apply(&view) {
		t.Fatal("view refused")
	}
	f.join("nonce-player-0002", "")
	if f.role.players.Connection("nonce-player-0002").Proof() != nil {
		t.Fatal("a proof without sealing keys")
	}
}

func TestCredentialsOfANonce(t *testing.T) {
	f := newHLSFixture(t)
	secret, _ := mc.DecodeHex(f.secret)
	seen := map[int64]bool{}
	for index, issued := range []int64{5_000_000, 5_000_000, 1_000_000, 1_000_000, 5_000_000} {
		credential, _ := mc.MintPlaybackCredential(secret, mc.PlaybackCredential{SessionID: testSession, Identity: "user-1", Nonce: "nonce-player-0001", IssuedAtMS: issued})
		access := broadcast.HLSAccess{Nonce: "nonce-player-0001", Identity: "user-1", Kind: mc.KindHuman, Role: mc.RoleSubscribe, Credential: credential, IssuedMS: issued}
		f.role.players.Multivariant(&access, f.role.players.Now()).Done(0)
		minted, err := mc.VerifyPlaybackCredential(access.Credential, secret, testSession, issued)
		if err != nil || minted.IssuedAtMS != access.IssuedMS || seen[access.IssuedMS] || access.IssuedMS-issued > 5 {
			t.Fatalf("answer %d: %+v %v", index, minted, err)
		}
		seen[access.IssuedMS] = true
	}
}

func TestGrantProof(t *testing.T) {
	f := newHLSFixture(t)
	f.receipts = true
	receiptKey := mc.B64URL(make([]byte, 32))
	grant := func(nonce string) string {
		now := f.clock.Now().Unix()
		value, err := mc.MintReceiptGrant(mc.ReceiptGrant{KeyID: "rgk-1", Session: testSession, Nonce: nonce, Identity: "user-" + nonce, Role: mc.RoleSubscribe,
			Kind: mc.KindHuman, IssuedAt: now - 1, Expires: now + 600, Key: receiptKey}, f.grants)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	own := grant("nonce-player-0001")
	f.join("nonce-player-0001", "&receipt_grant="+own)
	if proof := f.role.players.Connection("nonce-player-0001").Proof(); proof == nil || proof.Type != mc.ProofGrant || *proof.Grant != own {
		t.Fatalf("%+v", proof)
	}
	for nonce, query := range map[string]string{"nonce-player-0002": "&receipt_grant=" + own,
		"nonce-player-0003": "&receipt_grant=" + grant("nonce-player-0003") + "&receipt_grant=" + grant("nonce-player-0003"), "nonce-player-0004": "&receipt_grant=brg1.x.y"} {
		f.join(nonce, query)
		if proof := f.role.players.Connection(nonce).Proof(); proof == nil || proof.Type != mc.ProofSealedToken {
			t.Fatalf("%s: %+v", nonce, proof)
		}
	}
	f.receipts = false
	f.join("nonce-player-0005", "&receipt_grant="+grant("nonce-player-0005"))
	if proof := f.role.players.Connection("nonce-player-0005").Proof(); proof == nil || proof.Type != mc.ProofSealedToken {
		t.Fatalf("%+v", proof)
	}
	if _, playlist := f.get(f.join("nonce-player-0001", "&receipt_grant="+own)); strings.Contains(playlist, "receipt_grant") || strings.Contains(playlist, "brg1.") {
		t.Fatal("the grant is in a playlist")
	}
}

func BenchmarkServeSegment(b *testing.B) {
	f := newHLSFixture(b)
	f.get(f.join("nonce-player-0001", ""))
	path := "/v1/hls/" + testSession + "/1080p/seg_1.m4s?v=" + mc.PlaybackTag(f.role.node.PlaybackSecret(), "nonce-player-0001")
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			f.role.serve(httptest.NewRecorder(), request)
		}
	})
}
