package mediafleet

import (
	"context"
	"slices"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestMediaRecordFeatureAndCapability(t *testing.T) {
	for _, test := range []struct {
		roles        []string
		capabilities []string
		record       bool
	}{
		{[]string{"media.package"}, []string{"room.media", "room.media.package.v1", "room.media.record.v1"}, true},
		{[]string{"media.edge"}, []string{"room.media", "room.media.edge.v1"}, true},
		{[]string{"media.shield"}, []string{"room.media", "room.media.shield.v1"}, true},
		{[]string{"media.sfu", "media.relay"}, []string{"room.media", "room.media.sfu.v2", "room.media.relay.v1"}, true},
		{[]string{"media.ingest"}, []string{"room.media", "room.media.ingest.v1"}, true},
		{[]string{"media.transcode", "media.package"},
			[]string{"room.media", "room.media.transcode.v1", "room.media.package.v1", "room.media.record.v1"}, true},
	} {
		config := ingestWorker()
		config.Roles, config.CacheDir, config.CacheBytes = test.roles, t.TempDir(), 1<<30
		if got := config.Capabilities(); !slices.Equal(got, test.capabilities) {
			t.Errorf("%v: capabilities %v, want %v", test.roles, got, test.capabilities)
		}
		fleet, err := New(context.Background(), config)
		if err != nil {
			t.Fatal(err)
		}
		capacity := fleet.Capacity()
		if slices.Contains(capacity.Features, mediacontracts.WorkerFeatureMediaRecord) != test.record {
			t.Errorf("%v: features %v, media_record listed should be %v", test.roles, capacity.Features, test.record)
		}
		if err := contracts.ValidateWorkerMediaCapacity(*capacity); err != nil {
			t.Errorf("%v: capacity %v", test.roles, err)
		}
	}
}
