package contracts

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func recordOffer(t *testing.T, mutate func(details map[string]any)) json.RawMessage {
	t.Helper()
	read := func(path string, value any) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, value); err != nil {
			t.Fatal(err)
		}
	}
	var offer struct {
		Payload map[string]any `json:"payload"`
	}
	read(filepath.Join("testdata", "room-media", "valid", "offer-relay-v1.json"), &offer)
	var topologies struct {
		Valid []struct {
			Description string         `json:"description"`
			Topology    map[string]any `json:"topology"`
		} `json:"valid"`
	}
	read(filepath.Join("mediacontracts", "testdata", "vectors", "media-topology-v1.json"), &topologies)
	view := topologies.Valid[16].Topology
	if node, _ := view["view"].(map[string]any); node["node_id"] != "record-1" {
		t.Fatalf("vector 16 is not the record node's view: %s", topologies.Valid[16].Description)
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	session, project := "msn_test0000000000000000000000", "mprj_test0000000000000000000000"
	token, err := mediacontracts.MintToken(mediacontracts.TokenClaims{Audience: mediacontracts.DefaultTokenAudience,
		KeyID: mediacontracts.ServiceKeyIDPrefix + "1", Project: project, Session: session, Role: mediacontracts.RoleSubscribe,
		Identity: mediacontracts.NodeIdentityPrefix + "record-1", IssuedAt: 1798761540, Expires: 1798765140,
		Nonce: "svc-record-1-0000000000"}, key)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "media/" + project + "/" + session + "/mrec_0123456789abcdefghijklmnop/"
	payload := offer.Payload
	payload["workload_id"], payload["unit_id"] = "mwl_record-1", "mwl_record-1:unit"
	payload["required_capacity"] = map[string]any{"capability": "room.media.record.v1", "units": 1}
	paths := payload["path_authorizations"].(map[string]any)
	paths["source"].(map[string]any)["path_id"] = "mwl_record-1:unit/epoch-1/attempt-1/source"
	details := payload["details"].(map[string]any)
	details["profile"], details["node_id"], details["role"] = "record-sframe-v1", "record-1", "record"
	details["topology"], details["service_token"] = view, token
	details["recording"] = map[string]any{"recording_id": "mrec_0123456789abcdefghijklmnop", "bucket_prefix": prefix, "generation": 1}
	details["bucket_access"] = map[string]any{"prefix": prefix + "g1/", "methods": []string{"PUT"}, "credential": nil,
		"signer": map[string]any{"url": "https://media-api.example.net/v1/media/bucket-sign", "token": "bsg1.fixture-signer-token",
			"expires_at_ms": 1798848000000}}
	if mutate != nil {
		mutate(details)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestRecordNodeOffer(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := ValidateRoomMediaMessage("room_workload_offer", recordOffer(t, nil), now); err != nil {
		t.Fatalf("a record node offer: %v", err)
	}
	for path, mutate := range map[string]func(map[string]any){
		"details.recording": func(details map[string]any) { delete(details, "bucket_access"); details["recording"] = nil },
		"details.playback_secret": func(details map[string]any) {
			details["playback_secret"] = "a428b45d20fda1a6adb856ba89ff465ab86642db3674e24a7fbed170533300ba"
		},
	} {
		err := ValidateRoomMediaMessage("room_workload_offer", recordOffer(t, mutate), now)
		var issue *MediaNodeIssue
		if !errors.As(err, &issue) || issue.Path != path {
			t.Errorf("refusal at %s: got %v", path, err)
		}
	}
}
