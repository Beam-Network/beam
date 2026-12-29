package sfu

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
	"github.com/pion/webrtc/v4"
)

type receiptHarness struct {
	*rtcHarness
	offset atomic.Int64
	client ed25519.PrivateKey
	view   *mediacontracts.Topology
}

func newReceiptHarness(t *testing.T) *receiptHarness {
	t.Helper()
	h := &receiptHarness{rtcHarness: newRTCHarness(t, time.Second)}
	_, h.client, _ = ed25519.GenerateKey(rand.Reader)
	_, directory, _ := ed25519.GenerateKey(rand.Reader)
	reporter, err := usage.New(usage.Config{WorkloadID: "w1", SessionID: "msn_test", NodeID: "sfu-1", WorkerID: "worker-1", Role: mediacontracts.RoleSFU,
		Now:      func() time.Time { return time.Now().Add(time.Duration(h.offset.Load())) },
		Features: func() (bool, bool) { return true, true }}, h.key)
	if err != nil {
		t.Fatal(err)
	}
	h.session.opts.Usage = reporter
	view := *h.session.view
	view.Usage = &mediacontracts.UsageSettings{GrantKeys: []mediacontracts.ReceiptGrantKey{{KeyID: "rgk-1",
		PublicKey: mediacontracts.B64URL(directory.Public().(ed25519.PublicKey))}}}
	h.setView(&view)
	h.grant = func(token string) string {
		claims, _, _, err := mediacontracts.ParseTokenUnverified(token)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := mediacontracts.MintReceiptGrant(mediacontracts.ReceiptGrantFor(claims, "rgk-1",
			mediacontracts.B64URL(h.client.Public().(ed25519.PublicKey))), directory)
		if err != nil {
			t.Fatal(err)
		}
		return grant
	}
	return h
}

func (h *receiptHarness) setView(view *mediacontracts.Topology) {
	h.session.mu.Lock()
	h.session.view, h.view = view, view
	h.session.mu.Unlock()
}

func (h *receiptHarness) enforce(transports ...string) {
	view, settings := *h.view, *h.view.Usage
	settings.Receipts.Enforce = transports
	view.Usage = &settings
	h.setView(&view)
}

func (h *receiptHarness) sign(target resource, sequence int64) string {
	value, err := mediacontracts.SignReceipt(mediacontracts.Receipt{Session: "msn_test", Node: "sfu-1", Connection: target.metered().ID(),
		Nonce: target.token().Nonce, Sequence: sequence, ConnectedMS: 1 << 40, MediaBytes: 1 << 40}, h.client)
	if err != nil {
		h.t.Fatal(err)
	}
	return value
}

func (h *receiptHarness) request(method, path, token, contentType, body string) (int, string) {
	h.t.Helper()
	request, _ := http.NewRequest(method, h.server.URL+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", contentType)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer response.Body.Close()
	var failure mediacontracts.APIError
	_ = json.NewDecoder(response.Body).Decode(&failure)
	return response.StatusCode, failure.Error
}

func (h *receiptHarness) postReceipt(location, token, receipt string) (int, string) {
	return h.request(http.MethodPost, location+"/receipt", token, "application/json", fmt.Sprintf(`{"receipt":%q}`, receipt))
}

func watchEvents(client *rtcClient) chan map[string]any {
	events := make(chan map[string]any, 256)
	client.events.OnMessage(func(message webrtc.DataChannelMessage) {
		var event map[string]any
		if json.Unmarshal(message.Data, &event) == nil {
			select {
			case events <- event:
			default:
			}
		}
	})
	return events
}

func awaitEvent(t *testing.T, events chan map[string]any, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event := <-events:
			if match(event) {
				return event
			}
		case <-deadline:
			t.Fatal("no such event")
		}
	}
}

func TestReceiptsOfACall(t *testing.T) {
	h := newReceiptHarness(t)
	alice := h.join("alice")
	whep, whip := h.lookup("whep", alice.whep), h.lookup("whip", alice.whip)
	for path, target := range map[string]resource{"whep": whep, "whip": whip} {
		header := h.answered[path]
		if header.Get(mediacontracts.ReceiptConnectionHeader) != target.metered().ID() || strings.Contains(header.Get("Location"), "brg1.") ||
			!strings.Contains(header.Get("Access-Control-Expose-Headers"), mediacontracts.ReceiptConnectionHeader) {
			t.Fatalf("%s: %v", path, header)
		}
	}
	h.grant = nil
	bob := h.join("bob")
	if h.answered["whep"].Get(mediacontracts.ReceiptConnectionHeader) != "" {
		t.Fatal("a receipt connection without a grant")
	}
	waitFor(t, "media", 10*time.Second, func() bool { return alice.received.Load() > 10 && bob.received.Load() > 10 })

	events := watchEvents(alice)
	command := func(id, receipt string) string {
		_ = alice.events.SendText(fmt.Sprintf(`{"type":"receipt","id":%q,"receipt":%q}`, id, receipt))
		event := awaitEvent(t, events, func(event map[string]any) bool { return event["id"] == id || event["command_id"] == id })
		if event["type"] == "ack" {
			return "ack"
		}
		code, _ := event["code"].(string)
		return code
	}
	if got := command("r1", h.sign(whip, 1)); got != "ack" {
		t.Fatal(got)
	}
	if got := command("r2", h.sign(whip, 1)); got != "ack" {
		t.Fatal("the same again:", got)
	}
	if got := command("r3", h.sign(whip, 2)); got != "rate_limited" {
		t.Fatal(got)
	}
	if got := command("r4", "bmr1.x.y"); got != "receipt_invalid" {
		t.Fatal(got)
	}
	bobWhep := h.lookup("whep", bob.whep)
	if got := command("r5", h.sign(bobWhep, 1)); got != "receipt_connection" {
		t.Fatal(got)
	}

	if status, code := h.postReceipt(alice.whep, bob.token, h.sign(whep, 1)); status != http.StatusForbidden {
		t.Fatal(status, code)
	}
	if status, code := h.postReceipt(alice.whep, alice.token, h.sign(whip, 3)); status != http.StatusConflict || code != "receipt_connection" {
		t.Fatal(status, code)
	}
	if status, code := h.postReceipt(alice.whep, alice.token, h.sign(whep, 1)); status != http.StatusNoContent {
		t.Fatal(status, code)
	}
	forged := h.sign(whep, 2)
	if status, code := h.postReceipt(alice.whep, alice.token, forged[:len(forged)-4]+"AAAA"); status != http.StatusTooManyRequests && code != "receipt_invalid" {
		t.Fatal(status, code)
	}
	if status, code := h.postReceipt(bob.whep, bob.token, h.sign(bobWhep, 1)); status != http.StatusNotFound || code != "receipt_unbound" {
		t.Fatal(status, code)
	}
	if status, _ := h.request(http.MethodPost, alice.whep+"/receipt", alice.token, "application/json", strings.Repeat(" ", 3000)); status != http.StatusBadRequest {
		t.Fatal(status)
	}
	if status, code := h.postReceipt(alice.whep+"gone", alice.token, forged); status != http.StatusGone || code != "resource_gone" {
		t.Fatal(status, code)
	}

	h.offset.Store(int64(130 * time.Second))
	time.Sleep(3 * receiptSweep)
	if h.participants() != 2 || h.lookup("whep", alice.whep) == nil || h.session.opts.Usage.ReceiptRefusals() != 2 {
		t.Fatal("closed without enforcement", h.session.opts.Usage.ReceiptRefusals())
	}

	h.enforce("whip")
	closed := awaitEvent(t, events, func(event map[string]any) bool { return event["type"] == "connection_closed" })
	if closed["reason"] != "receipt_missing" || closed["connection_id"] != whip.metered().ID() {
		t.Fatal(closed)
	}
	waitFor(t, "the WHIP resource to close", 5*time.Second, func() bool { return h.lookup("whip", alice.whip) == nil })
	if status, code := h.request(http.MethodPatch, alice.whip, alice.token, fragContentType, ""); status != http.StatusGone || code != "resource_gone" {
		t.Fatal(status, code)
	}
	if h.lookup("whep", alice.whep) == nil {
		t.Fatal("WHEP closed though not enforced there")
	}

	if h.answered["whep"].Get("Access-Control-Expose-Headers") != "Location, ETag, Link" {
		t.Fatal(h.answered["whep"])
	}

	h.enforce("whip", "whep")
	if reason, _ := h.waitLeft("alice", 10*time.Second); reason != "timeout" {
		t.Fatal(reason)
	}
	if status, _ := h.postReceipt(alice.whep, alice.token, h.sign(whep, 9)); status != http.StatusGone {
		t.Fatal(status)
	}
	if h.lookup("whep", bob.whep) == nil || h.lookup("whip", bob.whip) == nil {
		t.Fatal("a connection without a receipt key was closed")
	}
}
