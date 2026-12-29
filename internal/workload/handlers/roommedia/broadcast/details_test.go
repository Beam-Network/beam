package broadcast

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestDetailsAcceptExcludedWorkers(t *testing.T) {
	payload := []byte(`{"session_id":"msn_a","profile":"x","node_id":"ingest-1","role":"ingest","excluded_workers":["86790232-fe00-483f-a344-58a160a50f63"]}`)
	var details Details
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&details); err != nil {
		t.Fatalf("details with excluded_workers refused: %v", err)
	}
	if len(details.ExcludedWorkers) != 1 || details.ExcludedWorkers[0] != "86790232-fe00-483f-a344-58a160a50f63" {
		t.Fatalf("excluded_workers = %v", details.ExcludedWorkers)
	}
}
