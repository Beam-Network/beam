package media

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestCapacityReportResentWithoutFeaturesForAnOlderCore(t *testing.T) {
	report := mediacontracts.CapacityReport{Workers: []mediacontracts.WorkerCapacity{
		{WorkerID: "worker-ingest-1", Features: []string{mediacontracts.WorkerFeatureChannelIngest}},
		{WorkerID: "worker-sfu-1"}}}
	var sent [][]string
	olderCore := func(report mediacontracts.CapacityReport) (json.RawMessage, error) {
		var features []string
		for _, worker := range report.Workers {
			features = append(features, worker.Features...)
		}
		sent = append(sent, features)
		if len(features) > 0 {
			return nil, &roomworkloads.MediaRefusal{Type: mediacontracts.CapacityReportType, Reason: "invalid_payload"}
		}
		return json.RawMessage(`{"accepted":true}`), nil
	}
	var fallback capacityFeatureFallback
	start := time.Now()
	if _, err := fallback.send(report, start, olderCore); err != nil {
		t.Fatalf("report refused for its features: %v, want it accepted without them", err)
	}
	if len(sent) != 2 || len(sent[0]) != 1 || len(sent[1]) != 0 {
		t.Fatalf("sent %v, want the report with features, then without", sent)
	}
	if len(report.Workers[0].Features) != 1 {
		t.Fatal("the caller's report lost its features")
	}
	sent = nil
	if _, err := fallback.send(report, start.Add(time.Minute), olderCore); err != nil || len(sent) != 1 || len(sent[0]) != 0 {
		t.Fatalf("next report: %v, sent %v, want one send without features", err, sent)
	}
	sent = nil
	if _, err := fallback.send(report, start.Add(capacityFeaturesRetry+time.Second), olderCore); err != nil || len(sent) != 2 || len(sent[0]) != 1 {
		t.Fatalf("after the retry interval: %v, sent %v, want features offered again", err, sent)
	}

	var current capacityFeatureFallback
	sent = nil
	newerCore := func(report mediacontracts.CapacityReport) (json.RawMessage, error) {
		sent = append(sent, report.Workers[0].Features)
		return json.RawMessage(`{"accepted":true}`), nil
	}
	if _, err := current.send(report, start, newerCore); err != nil || len(sent) != 1 || len(sent[0]) != 1 {
		t.Fatalf("S60 Core: %v, sent %v", err, sent)
	}

	other := func(mediacontracts.CapacityReport) (json.RawMessage, error) {
		return nil, &roomworkloads.MediaRefusal{Type: mediacontracts.CapacityReportType, Reason: "orchestrator_binding_mismatch"}
	}
	var refusal *roomworkloads.MediaRefusal
	if _, err := current.send(report, start, other); !errors.As(err, &refusal) || !current.refusedAt.IsZero() {
		t.Fatalf("another refusal: %v (fallback %v), want it returned as is", err, current.refusedAt)
	}
}

func TestCapacityReportResentWithoutLoadMetricsForAnOlderCore(t *testing.T) {
	gpu, memory := 0.42, int64(3_221_225_472)
	report := mediacontracts.CapacityReport{Workers: []mediacontracts.WorkerCapacity{{WorkerID: "worker-transcode-1",
		Load: mediacontracts.WorkerLoad{CPURatio: 0.3, Sessions: 8, GPURatio: &gpu, MemoryUsedBytes: &memory}}}}
	var sent []mediacontracts.WorkerLoad
	olderCore := func(report mediacontracts.CapacityReport) (json.RawMessage, error) {
		load := report.Workers[0].Load
		sent = append(sent, load)
		if load.GPURatio != nil || load.EncoderRatio != nil || load.MemoryUsedBytes != nil || load.MemoryLimitBytes != nil {
			return nil, &roomworkloads.MediaRefusal{Type: mediacontracts.CapacityReportType, Reason: "invalid_payload"}
		}
		return json.RawMessage(`{"accepted":true}`), nil
	}
	var fallback capacityFeatureFallback
	if _, err := fallback.send(report, time.Now(), olderCore); err != nil {
		t.Fatalf("report refused for its load metrics: %v, want it accepted without them", err)
	}
	if len(sent) != 2 || sent[1].CPURatio != 0.3 || sent[1].Sessions != 8 {
		t.Fatalf("sent %+v, want the report with load metrics, then without them and the rest kept", sent)
	}
	if report.Workers[0].Load.GPURatio == nil {
		t.Fatal("the caller's report lost its load metrics")
	}
}

func TestCapacityReportsTellWhetherCoreReadsLoadMetrics(t *testing.T) {
	memory := int64(3_221_225_472)
	withMetrics := mediacontracts.CapacityReport{Workers: []mediacontracts.WorkerCapacity{
		{WorkerID: "worker-edge-1", Features: []string{mediacontracts.WorkerFeatureMediaRecord}},
		{WorkerID: "worker-transcode-1", Load: mediacontracts.WorkerLoad{CPURatio: 0.3, MemoryUsedBytes: &memory}}}}
	withoutMetrics := mediacontracts.CapacityReport{Workers: []mediacontracts.WorkerCapacity{
		{WorkerID: "worker-edge-1", Features: []string{mediacontracts.WorkerFeatureMediaRecord}}}}
	lp8dCore := func(mediacontracts.CapacityReport) (json.RawMessage, error) {
		return json.RawMessage(`{"accepted":true}`), nil
	}
	olderCore := func(report mediacontracts.CapacityReport) (json.RawMessage, error) {
		if _, had := withoutNewerWorkerFields(report); had {
			return nil, &roomworkloads.MediaRefusal{Type: mediacontracts.CapacityReportType, Reason: capacityInvalidPayload}
		}
		return json.RawMessage(`{"accepted":true}`), nil
	}
	start := time.Now()
	send := func(fallback *capacityFeatureFallback, report mediacontracts.CapacityReport, at time.Time,
		core func(mediacontracts.CapacityReport) (json.RawMessage, error), want bool) {
		t.Helper()
		if _, err := fallback.send(report, at, core); err != nil {
			t.Fatal(err)
		}
		if fallback.readsLoadMetrics != want {
			t.Fatalf("Core reads load metrics: %v, want %v", fallback.readsLoadMetrics, want)
		}
	}

	var current capacityFeatureFallback
	send(&current, withoutMetrics, start, lp8dCore, false)
	send(&current, withMetrics, start, lp8dCore, true)
	send(&current, withoutMetrics, start.Add(time.Minute), lp8dCore, true)
	send(&current, withMetrics, start.Add(2*time.Minute), olderCore, false)

	var older capacityFeatureFallback
	send(&older, withMetrics, start, olderCore, false)
	send(&older, withMetrics, start.Add(time.Minute), lp8dCore, false)
	send(&older, withMetrics, start.Add(capacityFeaturesRetry+time.Second), olderCore, false)
	send(&older, withMetrics, start.Add(2*capacityFeaturesRetry+2*time.Second), lp8dCore, true)

	other := func(mediacontracts.CapacityReport) (json.RawMessage, error) {
		return nil, &roomworkloads.MediaRefusal{Type: mediacontracts.CapacityReportType, Reason: "orchestrator_binding_mismatch"}
	}
	if _, err := current.send(withMetrics, start.Add(capacityFeaturesRetry+3*time.Minute), other); err == nil || current.readsLoadMetrics {
		t.Fatalf("another refusal: %v, reads %v", err, current.readsLoadMetrics)
	}
	if _, err := older.send(withMetrics, start.Add(3*capacityFeaturesRetry), other); err == nil || !older.readsLoadMetrics {
		t.Fatalf("another refusal: %v, reads %v", err, older.readsLoadMetrics)
	}
}
