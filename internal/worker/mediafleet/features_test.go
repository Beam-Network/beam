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

func TestUsageFeaturesFollowTheAck(t *testing.T) {
	config := ingestWorker()
	config.Roles, config.StateDir = []string{"media.sfu"}, t.TempDir()
	fleet, err := New(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	want := func(what string, usageV2, receipts bool) {
		t.Helper()
		gotV2, gotReceipts := fleet.UsageFeatures()
		receipts = receipts && slices.Contains(workerFeatures, mediacontracts.WorkerFeatureMediaReceipts)
		if gotV2 != usageV2 || gotReceipts != receipts {
			t.Fatalf("%s: usage_v2 %v, media_receipts %v", what, gotV2, gotReceipts)
		}
		capacity := fleet.Capacity()
		if slices.Contains(capacity.Features, mediacontracts.WorkerFeatureUsageV2) != usageV2 ||
			slices.Contains(capacity.Features, mediacontracts.WorkerFeatureMediaReceipts) != receipts ||
			!slices.Contains(capacity.Features, mediacontracts.WorkerFeatureMediaBots) {
			t.Fatalf("%s: features %v", what, capacity.Features)
		}
		if err := contracts.ValidateWorkerMediaCapacity(*capacity); err != nil {
			t.Fatal(err)
		}
	}
	ack := func(features string) {
		t.Helper()
		payload := json.RawMessage(`{"type":"media_capacity_report_ack","accepted":true` + features + `}`)
		if err := fleet.Deliver(wcp.MediaControl{Type: mediacontracts.CapacityReportAckType, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	want("before any ack", false, false)
	ack(`,"features":["something_new","media_receipts"]`)
	want("receipts without v2", false, false)
	ack(`,"features":["usage_v2","media_receipts"]`)
	want("announced", true, true)
	if fleet, err = New(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	want("after a restart", true, true)
	if err := fleet.Deliver(wcp.MediaControl{Type: mediacontracts.CapacityReportAckType,
		Payload: json.RawMessage(`{"type":"media_capacity_report_ack","accepted":false,"reason":"retry_later"}`)}); err != nil {
		t.Fatal(err)
	}
	want("a refused report says nothing", true, true)
	ack("")
	want("withdrawn", false, false)
	if fleet, err = New(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	want("withdrawn, after a restart", false, false)
}

func TestNodeIncarnationFollowsTheAck(t *testing.T) {
	config := ingestWorker()
	config.Roles, config.StateDir = []string{"media.sfu"}, t.TempDir()
	fleet, err := New(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	want := func(what string, announced bool) {
		t.Helper()
		features := fleet.Capacity().Features
		listed := slices.Contains(features, mediacontracts.WorkerFeatureNodeIncarnation)
		if fleet.NodeIncarnation() != announced || listed != announced || slices.Contains(features, "slides_v1") {
			t.Fatalf("%s: node_incarnation %v, features %v", what, fleet.NodeIncarnation(), features)
		}
		if err := contracts.ValidateWorkerMediaCapacity(*fleet.Capacity()); err != nil {
			t.Fatal(err)
		}
	}
	ack := func(features string) {
		t.Helper()
		payload := json.RawMessage(`{"type":"media_capacity_report_ack","accepted":true` + features + `}`)
		if err := fleet.Deliver(wcp.MediaControl{Type: mediacontracts.CapacityReportAckType, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	want("before any ack", false)
	ack(`,"features":["node_incarnation","slides_v1"]`)
	want("announced", true)
	if fleet, err = New(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	want("after a restart", true)
	ack(`,"features":["usage_v2"]`)
	want("withdrawn", false)
}

func TestUsageReportVersions(t *testing.T) {
	fleet, err := New(context.Background(), ingestWorker())
	if err != nil {
		t.Fatal(err)
	}
	for schema, accepted := range map[string]bool{mediacontracts.UsageReportSchema: true, mediacontracts.UsageReportV2Schema: true, "beam-media-usage/v3": false} {
		err := fleet.SendUsageReport(mediacontracts.UsageReportMessage{WorkloadID: "wl-1", NodeID: "sfu-1", Report: mediacontracts.SignedEnvelope{Schema: schema}})
		if (err == nil) != accepted {
			t.Fatalf("%s: %v", schema, err)
		}
		if accepted {
			var message mediacontracts.UsageReportMessage
			if json.Unmarshal((<-fleet.Outbound()).Payload, &message) != nil || message.SchemaVersion != schema {
				t.Fatalf("%s: %+v", schema, message)
			}
		}
	}
}
