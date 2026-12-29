package roomworkloads

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func TestPlacementSkipsCoreExcludedWorkers(t *testing.T) {
	var details contracts.MediaUnitDetails
	if err := json.Unmarshal([]byte(`{"session_id":"msn_x","node_id":"ingest-1","role":"ingest","excluded_workers":["worker-unready-1","worker-drained-1"]}`), &details); err != nil {
		t.Fatal(err)
	}
	got := placementExclusions([]string{"worker-dispatcher"}, map[string]bool{"worker-draining": true}, details.ExcludedWorkers)
	slices.Sort(got)
	want := []string{"worker-dispatcher", "worker-drained-1", "worker-draining", "worker-unready-1"}
	if !slices.Equal(got, want) {
		t.Fatalf("exclusions = %v, want %v", got, want)
	}
	if got := placementExclusions(nil, nil, nil); len(got) != 0 {
		t.Fatalf("no exclusions: %v", got)
	}
}
