package mediafleet

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestEveryMediaWorkerListsLoadMetrics(t *testing.T) {
	for _, roles := range [][]string{{"media.sfu"}, {"media.ingest"}, {"media.edge"}, contracts.MediaWorkerRoles} {
		config := ingestWorker()
		config.Roles, config.StateDir, config.CacheDir, config.CacheBytes = roles, t.TempDir(), t.TempDir(), 1<<30
		fleet, err := New(context.Background(), config)
		if err != nil {
			t.Fatal(err)
		}
		payload := json.RawMessage(`{"type":"media_capacity_report_ack","accepted":true,"features":["usage_v2","media_receipts","node_incarnation"]}`)
		if err := fleet.Deliver(wcp.MediaControl{Type: mediacontracts.CapacityReportAckType, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		capacity := fleet.Capacity()
		if !slices.Contains(capacity.Features, contracts.MediaWorkerFeatureLoadMetrics) {
			t.Fatalf("%v: features %v without media_load_metrics", roles, capacity.Features)
		}
		if len(capacity.Features) > contracts.MediaWorkerFeaturesMax {
			t.Fatalf("%v: %d features", roles, len(capacity.Features))
		}
		if err := contracts.ValidateWorkerMediaCapacity(*capacity); err != nil {
			t.Fatalf("%v: %v", roles, err)
		}
	}
}
