package ingest

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

func TestIngestReceipts(t *testing.T) {
	f := newFixture(t)
	role := f.role(t, testSession, "n-ingest-receipts", "active", 2)
	now := time.Now()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-1", SessionID: testSession, NodeID: "n-ingest-receipts", WorkerID: "worker-ingest-1",
		Role: mc.RoleIngest, Now: func() time.Time { return now }, Features: func() (bool, bool) { return true, true }}, f.private)
	if err != nil {
		t.Fatal(err)
	}
	role.env.Usage = broadcast.NewUsage(reporter)
	_, client, _ := ed25519.GenerateKey(rand.Reader)
	grant := &mc.ReceiptGrant{Key: mc.B64URL(client.Public().(ed25519.PublicKey))}
	var closed []string
	closer := func(reason string) { closed = append(closed, reason) }
	tracks := []TrackInfo{{Codec: CodecOpus, OpusChannels: 2}}
	whip := role.whip
	bound, _ := role.startPublisher(ProtocolWHIP, "", "", admission{id: usage.NewConnectionID(), nonce: mcString("nonce-publisher-0001"),
		identity: mcString("user-1"), kind: mcString(mc.KindHuman), grant: grant}, closer, tracks, nil)
	bound.meter.Connect()
	whip.resources["w_bound"] = &whipResource{id: "w_bound", publisher: bound}
	post := func(resource, body string) (int, string) {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/v1/ingest/"+testSession+"/whip/"+resource+"/receipt", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		whip.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}
	value, err := mc.SignReceipt(mc.Receipt{Session: testSession, Node: "n-ingest-receipts", Connection: bound.meter.ID(), Nonce: "nonce-publisher-0001", Sequence: 1}, client)
	if err != nil {
		t.Fatal(err)
	}
	receipt := fmt.Sprintf(`{"receipt":%q}`, value)
	for _, check := range []struct {
		resource, body string
		status         int
		code           string
	}{{"w_bound", receipt, http.StatusNoContent, ""}, {"w_bound", receipt, http.StatusNoContent, ""}, {"w_bound", `{"receipt":"bmr1.x"}`, http.StatusBadRequest, "receipt_invalid"},
		{"w_bound", `{}`, http.StatusBadRequest, "invalid_request"}, {"w_gone", receipt, http.StatusGone, "resource_gone"}} {
		if status, body := post(check.resource, check.body); status != check.status || !strings.Contains(body, check.code) {
			t.Fatalf("%s %s: %d %s", check.resource, check.body, status, body)
		}
	}
	now = now.Add(121 * time.Second)
	role.checkReceipts()
	if len(closed) != 0 || reporter.ReceiptRefusals() != 1 {
		t.Fatalf("closed without enforcement: %v, %d counted", closed, reporter.ReceiptRefusals())
	}
	next := *role.node.Topology()
	next.Revision, next.View = next.Revision+1, &mc.TopologyView{NodeID: "n-ingest-receipts"}
	next.Usage = &mc.UsageSettings{Receipts: mc.UsageReceipts{Enforce: []string{"whip"}}}
	if !role.node.Apply(&next) {
		t.Fatal("view not applied")
	}
	role.checkReceipts()
	if len(closed) != 1 || closed[0] != "timeout" {
		t.Fatalf("closed %v, want once as lost", closed)
	}
	role.endPublisher(bound, nil)
	encoder, _ := role.startPublisher(ProtocolWHIP, sessionKeyID, digest(sessionKey), admission{}, closer, tracks, nil)
	encoder.meter.Connect()
	whip.resources["w_encoder"] = &whipResource{id: "w_encoder", publisher: encoder}
	if status, body := post("w_encoder", receipt); status != http.StatusNotFound || !strings.Contains(body, "receipt_unbound") {
		t.Fatal(status, body)
	}
	now = now.Add(10 * time.Minute)
	role.checkReceipts()
	if encoder.Reason() != "" || len(closed) != 1 {
		t.Fatal("an encoder without a receipt key was closed:", encoder.Reason())
	}
}

func TestPublisherClass(t *testing.T) {
	state := &publisherState{}
	start := time.Now()
	if class := state.mediaClass(start); class != "" {
		t.Fatal(class)
	}
	state.saw(Unit{}, TrackInfo{Codec: CodecOpus})
	if class := state.mediaClass(start); class != mc.ClassAudio {
		t.Fatal(class)
	}
	state.saw(Unit{Track: 1}, TrackInfo{Video: true, Codec: CodecH264})
	if class := state.mediaClass(start); class != mc.ClassSD {
		t.Fatal("a video of unknown size:", class)
	}

	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc6, 0x58}
	state.saw(Unit{Track: 1, Key: true, AU: [][]byte{{0x09, 0xf0}, sps}}, TrackInfo{Video: true, Codec: CodecH264})
	if class := state.mediaClass(start); class != mc.ClassFHD {
		t.Fatal(class, state.width.Load(), state.height.Load())
	}
	if class := state.mediaClass(time.Now().Add(time.Second)); class != "" {
		t.Fatal("media of the past:", class)
	}
}
