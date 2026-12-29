package edge

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

type hlsPlayer struct {
	f        *hlsFixture
	nonce    string
	key      ed25519.PrivateKey
	grant    string
	path     string
	objects  []string
	bytes    int64
	sequence int64
	address  string
}

func (f *hlsFixture) player(nonce string) *hlsPlayer {
	f.t.Helper()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	player := &hlsPlayer{f: f, nonce: nonce, key: key, address: "203.0.113.7:4000"}
	player.grant = f.mintGrant(nonce, key, 600)
	return player
}

func (f *hlsFixture) mintGrant(nonce string, key ed25519.PrivateKey, lifetime int64) string {
	f.t.Helper()
	now := f.clock.Now().Unix()
	grant, err := mc.MintReceiptGrant(mc.ReceiptGrant{KeyID: "rgk-1", Session: testSession, Nonce: nonce, Identity: "user-" + nonce, Role: mc.RoleSubscribe,
		Kind: mc.KindHuman, IssuedAt: now - 1, Expires: now + lifetime, Key: mc.B64URL(key.Public().(ed25519.PublicKey))}, f.grants)
	if err != nil {
		f.t.Fatal(err)
	}
	return grant
}

func (p *hlsPlayer) open(query string) {
	p.f.t.Helper()
	p.path = p.f.join(p.nonce, query)
	if status := p.reload(); status != http.StatusOK {
		p.f.t.Fatal(status)
	}
}

func (p *hlsPlayer) reload() int {
	status, playlist := p.f.get(p.path)
	if status == http.StatusOK {
		p.objects = objects(playlist)
		p.bytes += int64(len(playlist))
	}
	return status
}

func (p *hlsPlayer) segment() int {
	status, body := p.f.get("1080p/" + p.objects[2])
	p.bytes += int64(len(body))
	return status
}

func (p *hlsPlayer) post(body string) (int, mc.HLSReceiptAnswer, string) {
	p.f.t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/hls/"+testSession+"/receipt", strings.NewReader(body))
	request.RemoteAddr = p.address
	recorder := httptest.NewRecorder()
	p.f.role.serve(recorder, request)
	var answer mc.HLSReceiptAnswer
	var failure mc.APIError
	_ = json.Unmarshal(recorder.Body.Bytes(), &answer)
	_ = json.Unmarshal(recorder.Body.Bytes(), &failure)
	return recorder.Code, answer, failure.Error
}

func (p *hlsPlayer) ask() (int, mc.HLSReceiptAnswer, string) {
	return p.post(fmt.Sprintf(`{"grant":%q,"receipt":null}`, p.grant))
}

func (p *hlsPlayer) sign(connection string, connectedMS, bytes int64) (int, mc.HLSReceiptAnswer, string) {
	return p.signFrom("", connection, connectedMS, bytes)
}

func (p *hlsPlayer) signFrom(peer, connection string, connectedMS, bytes int64) (int, mc.HLSReceiptAnswer, string) {
	p.sequence++
	value, err := mc.SignReceipt(mc.Receipt{Session: testSession, Node: "edge-1", Connection: connection, Nonce: p.nonce, Sequence: p.sequence,
		ConnectedMS: connectedMS, MediaBytes: bytes, Peer: peer}, p.key)
	if err != nil {
		p.f.t.Fatal(err)
	}
	return p.post(fmt.Sprintf(`{"grant":%q,"receipt":%q}`, p.grant, value))
}

func (f *hlsFixture) enforce(transports ...string) {
	f.t.Helper()
	view, settings := *f.role.node.Topology(), *f.role.node.Topology().Usage
	view.Revision++
	settings.Receipts.Enforce = transports
	view.Usage = &settings
	if !f.role.node.Apply(&view) {
		f.t.Fatal("view refused")
	}
}

func newReceiptFixture(t *testing.T) *hlsFixture {
	t.Helper()
	f := newHLSFixture(t)
	f.receipts = true
	return f
}

func TestHLSReceiptConnections(t *testing.T) {
	f := newReceiptFixture(t)
	first, second := f.player("nonce-player-0001"), f.player("nonce-player-0001")
	f.receipts = false
	if status, _, code := first.ask(); status != http.StatusBadRequest || code != "invalid_request" {
		t.Fatal("receipts off:", status, code)
	}
	f.receipts = true
	first.open("&receipt_grant=" + first.grant)
	second.open("&receipt_grant=" + second.grant)
	status, one, _ := first.ask()
	_, two, _ := second.ask()
	if status != http.StatusOK || one.NodeID != "edge-1" || one.Sequence != 0 || one.ConnectionID == two.ConnectionID || !mc.UsageConnectionIDPattern.MatchString(one.ConnectionID) {
		t.Fatalf("%d %+v %+v", status, one, two)
	}

	first.open("&receipt_grant=" + first.grant)
	if _, again, _ := first.ask(); again.ConnectionID != one.ConnectionID {
		t.Fatalf("another connection for the same grant: %+v", again)
	}
	if status, answer, code := first.sign(one.ConnectionID, 1000, 100); status != http.StatusOK || answer.Sequence != 1 {
		t.Fatal(status, code)
	}
	if status, _, code := second.sign(one.ConnectionID, 1000, 100); status != http.StatusConflict || code != "receipt_connection" {
		t.Fatal(status, code)
	}
	if status, _, code := first.sign(one.ConnectionID, 2000, 200); status != http.StatusTooManyRequests || code != "rate_limited" {
		t.Fatal(status, code)
	}

	stranger := f.player("nonce-player-0009")
	if status, _, code := stranger.ask(); status != http.StatusNotFound || code != "receipt_unbound" {
		t.Fatal(status, code)
	}
	plain := f.player("nonce-player-0002")
	plain.open("")
	if status, _, code := plain.ask(); status != http.StatusNotFound || code != "receipt_unbound" {
		t.Fatal("a connection opened with its token was bound late:", status, code)
	}
	for body, want := range map[string]string{`{}`: "invalid_request", `{"grant":"brg1.x.y","receipt":null}`: "invalid_request",
		fmt.Sprintf(`{"grant":%q,"receipt":"bmr1.x"}`, first.grant): "receipt_invalid", strings.Repeat("x", 3000): "invalid_request",
		fmt.Sprintf(`{"grant":%q,"receipt":null,"more":1}`, first.grant): "invalid_request"} {
		if status, _, code := first.post(body); status != http.StatusBadRequest || code != want {
			t.Fatalf("%.40s: %d %s", body, status, code)
		}
	}

	for index := range 200 {
		other := f.player(fmt.Sprintf("nonce-office-%06d", index))
		for range 3 {
			if status, _, _ := other.ask(); status == http.StatusTooManyRequests {
				t.Fatal("limited at viewer", index)
			}
		}
	}
	limited := false
	for range 61 {
		status, _, _ := second.ask()
		limited = limited || status == http.StatusTooManyRequests
	}
	second.address = "203.0.113.8:4000"
	if status, _, _ := second.ask(); !limited || status != http.StatusOK {
		t.Fatal("limits:", limited, status)
	}
}

func TestHLSReceiptPeer(t *testing.T) {
	f := newReceiptFixture(t)
	f.enforce("hls")
	player := f.player("nonce-player-0001")
	player.open("&receipt_grant=" + player.grant)
	_, answer, _ := player.ask()
	longestHost := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("b", 61)
	peers := []string{"w7k2m9.edge.example.net", "", "203.0.113.7", longestHost, "2001:db8::7"}
	connected := int64(0)
	for second := 1; second <= 20*len(peers); second++ {
		f.clock.Add(time.Second)
		connected += 1000
		if second%4 == 0 && (player.reload() != http.StatusOK || player.segment() != http.StatusOK) {
			t.Fatal("refused at", second)
		}
		if second%20 == 0 {
			peer := peers[second/20-1]
			if status, signed, code := player.signFrom(peer, answer.ConnectionID, connected, player.bytes); status != http.StatusOK || signed.Sequence != player.sequence {
				t.Fatalf("peer %q: %d %+v %s", peer, status, signed, code)
			}
		}
	}
}

func TestHLSLateBind(t *testing.T) {
	f := newReceiptFixture(t)
	f.enforce("hls")
	player := f.player("nonce-player-0001")
	player.open("&receipt_grant=" + player.grant)
	_, before, _ := player.ask()
	player.sign(before.ConnectionID, 1000, player.bytes)
	f.clock.Add(10 * time.Second)
	view := f.role.node.Topology()
	f.role = f.newRole(view, nil)
	if status := player.reload(); status != http.StatusOK {
		t.Fatal(status)
	}
	unbound := f.role.players.Connection(player.nonce)
	if unbound.ReceiptBound() || unbound.Proof() != nil {
		t.Fatal("bound or proven without a credential")
	}

	other := f.player("nonce-player-0001")
	other.grant = f.mintGrant("nonce-player-0002", other.key, 600)
	if status, _, code := other.ask(); status != http.StatusNotFound || code != "receipt_unbound" {
		t.Fatal(status, code)
	}
	f.clock.Add(2 * time.Second)
	status, _, code := player.sign(before.ConnectionID, 13_000, player.bytes)
	if status != http.StatusConflict || code != "receipt_connection" {
		t.Fatal(status, code)
	}
	status, after, _ := player.ask()
	bound := f.role.players.Connection(player.nonce)
	if status != http.StatusOK || after.ConnectionID != bound.ID() || after.ConnectionID == before.ConnectionID || bound == unbound || !bound.ReceiptBound() {
		t.Fatalf("%d %+v", status, after)
	}
	if proof := bound.Proof(); proof == nil || proof.Type != mc.ProofGrant || *proof.Grant != player.grant || !unbound.Ended() {
		t.Fatalf("%+v", proof)
	}
	if status := player.reload(); status != http.StatusOK || f.role.players.Connection(player.nonce) != bound || player.segment() != http.StatusOK {
		t.Fatal("the player left its bound connection")
	}

	player.sequence = 0
	signed := int64(0)
	for second := range 300 {
		f.clock.Add(time.Second)
		player.address = fmt.Sprintf("203.0.113.%d:1", second%250)
		signed += 1000
		if second%60 == 0 {
			if status, _, code := player.sign(after.ConnectionID, signed, player.bytes); status != http.StatusOK {
				t.Fatal(second, status, code)
			}
		}
		if second%4 == 0 && player.reload() != http.StatusOK {
			t.Fatal("refused at", second)
		}
	}

	late := f.player("nonce-player-0003")
	late.grant = f.mintGrant("nonce-player-0003", late.key, 60)
	late.open("&receipt_grant=" + late.grant)
	f.role = f.newRole(f.role.node.Topology(), nil)
	f.clock.Add(200 * time.Second)
	late.reload()
	late.address = "203.0.113.251:1"
	if status, _, code := late.ask(); status != http.StatusOK || f.role.players.Connection(late.nonce).Proof() != nil {
		t.Fatal(status, code)
	}
}

func TestHLSLateBindRefusals(t *testing.T) {
	f := newReceiptFixture(t)
	player := f.player("nonce-player-0001")
	secret, _ := mc.DecodeHex(f.secret)
	elsewhere := func() string {
		credential, err := mc.MintPlaybackCredential(secret, mc.PlaybackCredential{SessionID: testSession, Identity: "user-" + player.nonce,
			Nonce: player.nonce, IssuedAtMS: time.Now().UnixMilli() - 60_000})
		if err != nil {
			t.Fatal(err)
		}
		return "1080p/playlist.m3u8?pc=" + credential
	}
	player.path = elsewhere()
	player.reload()
	f.clock.Add(time.Minute)
	player.open("")
	if status, _, code := player.ask(); status != http.StatusNotFound || code != "receipt_unbound" {
		t.Fatal("bound a connection its token opened:", status, code)
	}
	f.clock.Add(time.Minute)
	player.path = elsewhere()
	player.reload()
	now := f.clock.Now().Unix()
	player.grant, _ = mc.MintReceiptGrant(mc.ReceiptGrant{KeyID: "rgk-1", Session: testSession, Nonce: player.nonce, Identity: "user-" + player.nonce,
		Role: mc.RoleSubscribe, Kind: mc.KindHuman, IssuedAt: now - 1000, Expires: now + 600, Key: mc.B64URL(player.key.Public().(ed25519.PublicKey))}, f.grants)
	if status, _, code := player.ask(); status != http.StatusConflict || code != "receipt_connection" {
		t.Fatal("a grant older than the token:", status, code)
	}
	player.grant = f.mintGrant(player.nonce, player.key, 600)
	if status, _, code := player.ask(); status != http.StatusOK {
		t.Fatal(status, code)
	}

	paths := map[string]bool{}
	for range 50 {
		paths[f.join("nonce-player-0002", "")] = true
	}
	if len(paths) != 50 {
		t.Fatalf("%d credentials for 50 answers", len(paths))
	}
}

func TestHLSReceiptMissing(t *testing.T) {
	f := newReceiptFixture(t)
	player, plain := f.player("nonce-player-0001"), f.player("nonce-player-0002")
	player.open("&receipt_grant=" + player.grant)
	plain.open("")
	_, first, _ := player.ask()
	play := func(seconds int) (refusedAt int) {
		refusedAt = -1
		for second := range seconds {
			f.clock.Add(time.Second)
			if second%4 != 0 {
				continue
			}
			if status := plain.reload(); status != http.StatusOK {
				t.Fatal("a player without a key:", status)
			}
			if status := player.reload(); status != http.StatusOK && refusedAt < 0 {
				refusedAt = second
			}
			if player.segment() != http.StatusOK {
				t.Fatal("a segment was refused")
			}
		}
		return refusedAt
	}
	if at := play(200); at >= 0 {
		t.Fatal("refused without enforcement at", at)
	}
	f.enforce("hls")
	if at := play(8); at != 0 {
		t.Fatal("not refused:", at)
	}
	status, body := f.get(player.path)
	if status != http.StatusForbidden || !strings.Contains(body, "receipt_missing") {
		t.Fatal(status, body)
	}
	player.open("&receipt_grant=" + player.grant)
	if _, again, _ := player.ask(); again.ConnectionID == first.ConnectionID {
		t.Fatal("the closed connection is current")
	}
	if at := play(200); at < 116 || at > 126 {
		t.Fatal("refused at", at)
	}
}

func TestHLSRefusedWithoutPlaylists(t *testing.T) {
	f := newReceiptFixture(t)
	f.enforce("hls")
	player := f.player("nonce-player-0001")
	player.open("&receipt_grant=" + player.grant)
	bound := f.role.players.Connection(player.nonce)
	for range 130 {
		f.clock.Add(time.Second)
		if player.segment() != http.StatusOK {
			t.Fatal("a segment was refused")
		}
	}
	unbound := f.role.players.Connection(player.nonce)
	_, before := bound.Totals(0)
	if !bound.Ended() || unbound == bound || unbound.ReceiptBound() {
		t.Fatal("still bound without a receipt")
	}
	player.segment()
	_, after := bound.Totals(0)
	if _, bytes := unbound.Totals(0); before != after || bytes < 50_000 {
		t.Fatalf("%d bytes on the bound connection, %d on the other", after-before, bytes)
	}
	if f.role.players.Anonymous() != nil {
		t.Fatal("anonymous bytes")
	}

	if status, _, code := player.ask(); status != http.StatusNotFound || code != "receipt_unbound" {
		t.Fatal(status, code)
	}
	if status := player.reload(); status != http.StatusForbidden {
		t.Fatal(status)
	}
	f.clock.Add(time.Second)
	player.open("&receipt_grant=" + player.grant)
	if again := f.role.players.Connection(player.nonce); again == bound || !again.ReceiptBound() {
		t.Fatal("the grant opened no connection")
	}

	last := f.role.players.Connection(player.nonce)
	request := httptest.NewRequest(http.MethodGet, "/v1/hls/"+testSession+"/1080p/"+player.objects[2], nil)
	held := f.role.players.Object(request, broadcast.HLSAccess{}, "1080p", true, f.role.players.Now())
	f.clock.Add(121 * time.Second)
	f.role.players.Sweep()
	held.Done(10)
	if !last.Ended() {
		t.Fatal("not swept")
	}
}

func TestHLSOnlyAnAgreeingReceiptRenews(t *testing.T) {
	for share, want := range map[int64][2]int{0: {121, 125}, 100: {179, 184}} {
		f := newReceiptFixture(t)
		f.enforce("hls")
		player := f.player("nonce-player-0001")
		player.open("&receipt_grant=" + player.grant)
		_, answer, _ := player.ask()
		refused := -1
		for second := 1; second < 300 && refused < 0; second++ {
			f.clock.Add(time.Second)
			if second%2 == 0 && player.reload() != http.StatusOK {
				refused = second
			}
			for range 30 {
				player.segment()
			}
			if second == 59 {
				if status, _, code := player.sign(answer.ConnectionID, 59_000, player.bytes*share/100); status != http.StatusOK {
					t.Fatal(status, code)
				}
			}
		}
		if refused < want[0] || refused > want[1] {
			t.Fatalf("%d %% signed: refused at %d s", share, refused)
		}
	}
}

func TestHLSReceiptBytesOfAnEndedConnection(t *testing.T) {
	f := newReceiptFixture(t)
	f.enforce("hls")
	first, second := f.player("nonce-player-0001"), f.player("nonce-player-0001")
	first.open("&receipt_grant=" + first.grant)
	_, answer, _ := first.ask()
	for at := range 30 {
		f.clock.Add(time.Second)
		if at%4 == 0 {
			first.reload()
		}
		for range 30 {
			first.segment()
		}
		if at%10 == 5 {
			first.sign(answer.ConnectionID, int64(at)*1000, first.bytes/2)
		}
	}
	second.open("&receipt_grant=" + second.grant)
	_, answer, _ = second.ask()
	for at := range 60 {
		f.clock.Add(time.Second)
		if at%10 == 5 {
			second.sign(answer.ConnectionID, int64(at)*1000, second.bytes)
		}
		if at%4 == 0 && second.reload() != http.StatusOK {
			return
		}
	}
	t.Fatal("half of a connection was forgiven when it ended")
}

func TestHLSMultivariantChecksReceipts(t *testing.T) {
	f := newReceiptFixture(t)
	f.enforce("hls")
	player := f.player("nonce-player-0001")
	player.open("&receipt_grant=" + player.grant)
	first := f.role.players.Connection(player.nonce)
	for second := range 117 {
		f.clock.Add(time.Second)
		if second%4 == 0 && player.reload() != http.StatusOK {
			t.Fatal("refused at", second)
		}
	}
	f.clock.Add(5 * time.Second)
	player.open("&receipt_grant=" + player.grant)
	if again := f.role.players.Connection(player.nonce); again == first || !first.Ended() {
		t.Fatal("a multivariant request continued a connection without receipts")
	}
}

func TestHLSReceiptBytesOfSeveralConnections(t *testing.T) {

	f := newReceiptFixture(t)
	f.enforce("hls")
	player := f.player("nonce-player-0001")
	player.open("&receipt_grant=" + player.grant)
	_, answer, _ := player.ask()
	refused := -1
	var beside *hlsPlayer
	for second := range 600 {
		if second%100 == 0 {
			beside = f.player("nonce-player-0001")
			beside.open("&receipt_grant=" + beside.grant)
		}
		f.clock.Add(time.Second)
		if second%20 == 1 {
			beside.reload()
		}
		if second%4 == 1 && player.reload() != http.StatusOK {
			refused = second
			break
		}
		for range 30 {
			player.segment()
		}
		if second%20 == 5 {
			player.sign(answer.ConnectionID, int64(second)*1000, player.bytes*65/100)
		}
	}
	if refused < 60 || refused > 300 {
		t.Fatal("hidden behind a connection that never signs: refused at", refused)
	}

	f = newReceiptFixture(t)
	f.enforce("hls")
	honest, plain := f.player("nonce-player-0001"), f.player("nonce-player-0001")
	honest.open("&receipt_grant=" + honest.grant)
	plain.open("")
	_, answer, _ = honest.ask()
	for second := range 600 {
		f.clock.Add(time.Second)
		if second%4 == 1 && honest.reload() != http.StatusOK {
			t.Fatal("an honest tab beside one without a key: refused at", second)
		}
		for range 10 {
			honest.segment()
		}
		if second < 300 {
			if second%4 == 0 {
				plain.reload()
			}
			for range 60 {
				plain.segment()
			}
		}

		if second%100 == 25 || second > 400 && second%20 == 5 {
			honest.sign(answer.ConnectionID, int64(second)*1000, honest.bytes)
		}
	}

	f = newReceiptFixture(t)
	f.enforce("hls")
	one, two := f.player("nonce-player-0001"), f.player("nonce-player-0001")
	one.open("&receipt_grant=" + one.grant)
	two.open("&receipt_grant=" + two.grant)
	f.role = f.newRole(f.role.node.Topology(), nil)
	for second := range 300 {
		f.clock.Add(time.Second)
		for index, tab := range []*hlsPlayer{one, two} {
			if second%4 == index && tab.reload() != http.StatusOK {
				t.Fatal("refused at", second)
			}
			for range 20 {
				tab.segment()
			}
			if second%20 == 5 {
				if status, _, code := tab.ask(); status != http.StatusNotFound || code != "receipt_unbound" {
					t.Fatal(second, status, code)
				}
			}
		}
	}

	f = newReceiptFixture(t)
	f.enforce("hls")
	one, two = f.player("nonce-player-0001"), f.player("nonce-player-0001")
	one.open("&receipt_grant=" + one.grant)
	two.open("&receipt_grant=" + two.grant)
	f.role = f.newRole(f.role.node.Topology(), nil)
	one.reload()
	_, answer, _ = one.ask()
	bound := f.role.players.Connection(one.nonce)
	if answer.ConnectionID != bound.ID() {
		t.Fatal("not bound late")
	}
	f.clock.Add(time.Second)
	two.reload()
	if other := f.role.players.Connection(two.nonce); other == bound || other.ReceiptBound() {
		t.Fatal("another credential on the bound connection")
	}
}

func TestHLSReceiptBytes(t *testing.T) {
	run := func(tabs, segments int, share int64) (refused int) {
		f := newReceiptFixture(t)
		f.enforce("hls")
		players := make([]*hlsPlayer, tabs)
		ids := make([]string, tabs)
		for index := range players {
			players[index] = f.player("nonce-player-0001")
			players[index].open("&receipt_grant=" + players[index].grant)
			_, answer, _ := players[index].ask()
			ids[index] = answer.ConnectionID
		}
		for second := range 400 {
			f.clock.Add(time.Second)
			for index, player := range players {
				player.address = fmt.Sprintf("203.0.%d.%d:1", index, second%250)
				if second%4 == index {
					if player.reload() != http.StatusOK {
						return second
					}
				}
				for range segments * (2 + 3*index) / 2 {
					player.segment()
				}

				if second%(20+40*index) == 5 {
					if status, _, code := player.sign(ids[index], int64(second)*1000, player.bytes*share/100); status != http.StatusOK {
						t.Fatal(second, index, status, code)
					}
				}
			}
		}
		return -1
	}
	for tabs := 1; tabs <= 2; tabs++ {
		if at := run(tabs, 20, 97); at >= 0 {
			t.Fatalf("%d honest tabs refused at %d s", tabs, at)
		}
		if at := run(tabs, 20, 65); at < 60 || at > 200 {
			t.Fatalf("%d tabs that hide a third: refused at %d s", tabs, at)
		}
	}

	if at := run(1, 1, 0); at < 180 {
		t.Fatalf("a low bitrate that hides everything: refused at %d s", at)
	}
}
