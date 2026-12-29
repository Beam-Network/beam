package roommedia

import (
	"encoding/json"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestNodeRuntimeReportsAppliedView(t *testing.T) {
	if viewVersion(nil) != nil {
		t.Fatal("no view, no version")
	}
	version := viewVersion(&mediacontracts.Topology{Epoch: 2, Revision: 7})
	if version == nil || version.Epoch != 2 || version.Revision != 7 {
		t.Fatalf("version = %+v", version)
	}
	encoded, err := mediacontracts.MarshalWire(mediacontracts.NodeRuntime{SchemaVersion: mediacontracts.NodeRuntimeSchema, Capability: "room.media.ingest.v1",
		NodeID: "ingest-1", WorkerID: "worker-ingest-1", NodeKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", Endpoints: []mediacontracts.TopologyEndpoint{},
		ExpiresAt: "2027-01-01T01:00:00Z", Topology: version})
	if err != nil {
		t.Fatal(err)
	}
	var decoded mediacontracts.NodeRuntime
	if err := mediacontracts.UnmarshalStrict(encoded, &decoded); err != nil || decoded.Topology == nil || decoded.Topology.Revision != 7 {
		t.Fatalf("runtime round trip: %v %s", err, encoded)
	}
	var raw map[string]any
	_ = json.Unmarshal(encoded, &raw)
	if _, ok := raw["topology"]; !ok {
		t.Fatalf("topology missing from %s", encoded)
	}
}
