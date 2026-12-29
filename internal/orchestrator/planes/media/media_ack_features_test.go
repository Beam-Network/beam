package media

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestCapacityAckForwardsOnlyCarriedFeatures(t *testing.T) {
	ack, ok := capacityAck(json.RawMessage(`{"type":"media_capacity_report_ack","accepted":true,"workers":1,` +
		`"features":["something_new","usage_v2","slides_v1","media_receipts","usage_v2","node_incarnation"]}`))
	if !ok {
		t.Fatal("ack refused")
	}
	if !slices.Equal(ack.Features, []string{"usage_v2", "media_receipts", "node_incarnation"}) || slices.Contains(ack.Features, "something_new") {
		t.Fatalf("features %v forwarded, carried %v", ack.Features, carriedAckFeatures)
	}
	ack, _ = capacityAck(json.RawMessage(`{"type":"media_capacity_report_ack","accepted":true,"features":["something_new"]}`))
	encoded, err := mediacontracts.MarshalWire(ack)
	if err != nil || ack.Features != nil {
		t.Fatalf("%v %s", err, encoded)
	}
	var fields map[string]any
	if json.Unmarshal(encoded, &fields) != nil {
		t.Fatal("ack")
	}
	if _, present := fields["features"]; present {
		t.Fatalf("an ack without carried features has the field: %s", encoded)
	}
}
