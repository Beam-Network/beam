package roomworkloads

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestUsageReportV2Verified(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(nil)
	other, _, _ := ed25519.GenerateKey(nil)
	report := mediacontracts.UsageReportV2{SchemaVersion: mediacontracts.UsageReportV2Schema, SessionID: "msn_1", NodeID: "sfu-1", WorkerID: "worker-1",
		Role: "sfu", TopologyEpoch: 3, Sequence: 7, PeriodStartMS: 1798761600000, PeriodEndMS: 1798761660000, Connections: []mediacontracts.UsageConnectionV2{}}
	sign := func(report mediacontracts.UsageReportV2) mediacontracts.UsageReportMessage {
		payload, err := mediacontracts.MarshalWire(report)
		if err != nil {
			t.Fatal(err)
		}
		return mediacontracts.UsageReportMessage{Type: mediacontracts.UsageReportType, SchemaVersion: mediacontracts.UsageReportV2Schema,
			WorkloadID: "mwl_1", NodeID: "sfu-1", Report: mediacontracts.SignEnvelope(mediacontracts.UsageReportV2Schema, payload, private)}
	}
	message := sign(report)
	head, _, signed, err := verifyUsageReport(message, "worker-1", []MediaNode{{NodeID: "sfu-1", nodeKey: public}})
	if err != nil || !signed || head.Sequence != 7 || head.SessionID != "msn_1" || head.NodeID != "sfu-1" || head.WorkerID != "worker-1" || head.Role != "sfu" ||
		head.TopologyEpoch != 3 || head.PeriodStartMS != 1798761600000 || head.PeriodEndMS != 1798761660000 {
		t.Fatalf("%+v %v %v", head, signed, err)
	}
	if _, _, _, err := verifyUsageReport(message, "worker-1", []MediaNode{{NodeID: "sfu-1", nodeKey: other}}); err == nil {
		t.Fatal("another key accepted")
	}
	if head, _, signed, err := verifyUsageReport(message, "worker-1", []MediaNode{{NodeID: "sfu-1"}}); err != nil || signed || head.Sequence != 7 {
		t.Fatalf("before the key is known: %+v %v %v", head, signed, err)
	}

	relabelled := message
	relabelled.Report.Schema = mediacontracts.UsageReportSchema
	leaking := report
	leaking.WorkerID = "bsk_" + strings.Repeat("A", 43)
	for name, bad := range map[string]mediacontracts.UsageReportMessage{"relabelled": relabelled, "credential": sign(leaking)} {
		for _, candidates := range [][]MediaNode{{{NodeID: "sfu-1", nodeKey: public}}, {{NodeID: "sfu-1"}}} {
			if _, _, _, err := verifyUsageReport(bad, "worker-1", candidates); err == nil {
				t.Fatalf("%s accepted", name)
			}
		}
	}
}

func TestViewsWithUsageSettingsPass(t *testing.T) {
	data, err := os.ReadFile("../../workload/contracts/mediacontracts/testdata/vectors/media-topology-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors map[string]json.RawMessage
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	checked := 0
	var walk func(raw json.RawMessage)
	walk = func(raw json.RawMessage) {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) == nil {
			if _, hasUsage := object["usage"]; hasUsage && object["view"] != nil && object["nodes"] != nil {
				if topology, err := mediacontracts.ValidateTopologyJSON(raw); err == nil && topology.Usage != nil {
					checked++
				}
			}
			for _, value := range object {
				walk(value)
			}
			return
		}
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil {
			for _, value := range list {
				walk(value)
			}
		}
	}
	for _, raw := range vectors {
		walk(raw)
	}
	if checked == 0 {
		t.Fatal("no valid view with usage in the vectors")
	}
}
