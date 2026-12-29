package roommedia

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/roommediatest"
)

func withEnvelope(t *testing.T, spec domain.Spec, change func(map[string]json.RawMessage)) domain.Spec {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(spec.Payload, &envelope); err != nil {
		t.Fatal(err)
	}
	change(envelope)
	payload, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	spec.Payload = payload
	return spec
}

func TestNodeAssignmentCarriesLoadMetrics(t *testing.T) {
	transcode := roommediatest.NewTranscode(t)
	asked := withEnvelope(t, transcode.Spec, func(envelope map[string]json.RawMessage) { envelope["load_metrics"] = json.RawMessage("true") })
	for name, test := range map[string]struct {
		spec domain.Spec
		want bool
	}{"without load_metrics": {transcode.Spec, false}, "with load_metrics": {asked, true}} {
		worker, view, err := decodeNodeSpec(test.spec)
		if err != nil || worker.LoadMetrics != test.want {
			t.Fatalf("%s: decoded load_metrics %v, %v; want %v", name, worker.LoadMetrics, err, test.want)
		}
		if _, err := broadcast.DecodeSpec(test.spec, time.Now().UTC()); err != nil {
			t.Fatalf("%s: the broadcast roles refuse the assignment: %v", name, err)
		}
		handler := NewHandler(testMediaConfig())
		node, err := handler.newNode(test.spec, worker, view, false)
		_ = handler.Close()
		if err != nil || node.loadMetrics != test.want {
			t.Fatalf("%s: node load metrics %v, %v; want %v", name, node != nil && node.loadMetrics, err, test.want)
		}
	}
	unknown := withEnvelope(t, asked, func(envelope map[string]json.RawMessage) { envelope["load_metric"] = json.RawMessage("true") })
	if _, _, err := decodeNodeSpec(unknown); err == nil {
		t.Fatal("the node envelope accepted an unknown field")
	}
	legacy := withEnvelope(t, mediaSpec(t, "workload-legacy", "session-legacy"),
		func(envelope map[string]json.RawMessage) { envelope["load_metrics"] = json.RawMessage("true") })
	if decoded, err := decodeSpec(legacy); err != nil || !decoded.LoadMetrics {
		t.Fatalf("the legacy media envelope with load_metrics: %v", err)
	}
}

func TestNodeMetricsGoOnlyWhenAsked(t *testing.T) {
	fps, errors, publish, hits, misses, keyframes := 29.97, int64(1), int64(420), int64(90), int64(10), int64(2000)
	measured := mediacontracts.NodeLoad{Publishers: 1, Subscribers: 3, IngressBPS: 4_000_000, EgressBPS: 9_000_000, CPURatio: 0.25,
		EncoderFPS: &fps, EncoderErrors: &errors, SegmentPublishMS: &publish, CacheHits: &hits, CacheMisses: &misses,
		KeyframeIntervalMS: &keyframes}
	for _, asked := range []bool{false, true} {
		node := &Node{loadMetrics: asked}
		if node.currentLoad() != nil {
			t.Fatal("a load without a load source")
		}
		node.SetLoad(func() mediacontracts.NodeLoad { return measured })
		load := node.currentLoad()
		if load == nil || load.Publishers != 1 || load.Subscribers != 3 || load.IngressBPS != 4_000_000 || load.EgressBPS != 9_000_000 ||
			load.CPURatio != 0.25 {
			t.Fatalf("asked %v: load %+v", asked, load)
		}
		encoded, err := json.Marshal(load)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(encoded, &fields)
		for _, field := range []string{"encoder_fps", "encoder_errors", "segment_publish_ms", "cache_hits", "cache_misses", "keyframe_interval_ms"} {
			if _, sent := fields[field]; sent != asked {
				t.Fatalf("asked %v: %s sent %v in %s", asked, field, sent, encoded)
			}
		}
		if err := contracts.ValidateMediaNodeLoad(*load); err != nil {
			t.Fatalf("asked %v: %v", asked, err)
		}
	}
}
