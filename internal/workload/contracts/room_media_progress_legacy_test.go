package contracts

import (
	"encoding/json"
	"testing"
)

func TestStoredLegacyMediaRuntimeLoads(t *testing.T) {
	stored := `{"sequence":7790,"packets":7790,"bytes":8459189,"dropped":0,"tracks":[],"terminal_reason":"source_closed",
		"runtime":{"capability":"room.media.webrtc.v1","transport":"worker_sfu","base_url":"http://192.0.2.1:9462/v1/rooms/btr_flow_x",
		"access_token":"t","tls_certificate_sha256":"","expires_at":"2026-08-31T23:11:31Z"}}`
	var result MediaResultDetails
	if err := json.Unmarshal([]byte(stored), &result); err != nil {
		t.Fatalf("stored legacy result: %v", err)
	}
	if result.Runtime == nil || result.Runtime.Capability != "room.media.webrtc.v1" || result.Packets != 7790 {
		t.Fatalf("stored legacy result decoded as %+v", result)
	}
	var progress MediaProgressDetails
	if err := json.Unmarshal([]byte(stored), &progress); err == nil {
		t.Fatal("a progress with a terminal_reason must stay refused")
	}
	node := `{"sequence":1,"packets":0,"bytes":0,"dropped":0,"tracks":[],"runtime":{"schema_version":"` + RoomMediaNodeRuntimeSchema + `","unknown":1}}`
	if err := json.Unmarshal([]byte(node), &progress); err == nil {
		t.Fatal("a node runtime with an unknown field must stay refused")
	}
}
