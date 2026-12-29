package host

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestParseProgressReportKeepsEachValidField(t *testing.T) {
	report, err := ParseProgressReport(json.RawMessage(`{"steps":{"done":112,"total":300},"metrics":{"loss":0.58,"eval_loss":0.61},"sample":{"step":100,"text":"damaged"},"later":true}`))
	if err != nil {
		t.Fatal(err)
	}
	total := int64(300)
	want := ProgressReport{Steps: &runcontrol.ProgressCount{Done: 112, Total: &total},
		Metrics: map[string]float64{"loss": 0.58, "eval_loss": 0.61}, Sample: &runcontrol.ProgressSample{Step: 100, Text: "damaged"}}
	if !reflect.DeepEqual(report, want) {
		t.Fatalf("report = %+v, want %+v", report, want)
	}
}

func TestParseProgressReportDropsInvalidFields(t *testing.T) {
	nine := map[string]float64{}
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		nine[name] = 1
	}
	encodedNine, _ := json.Marshal(nine)
	for name, metrics := range map[string]string{
		"nine metrics":    string(encodedNine),
		"no metric":       `{}`,
		"upper case name": `{"Loss":0.5}`,
		"long name":       `{"` + strings.Repeat("a", 33) + `":0.5}`,
		"string value":    `{"loss":"0.5"}`,
		"null value":      `{"loss":null}`,
		"too large":       `{"loss":1e400}`,
		"not an object":   `[0.5]`,
	} {
		report, err := ParseProgressReport(json.RawMessage(`{"steps":{"done":1,"total":null},"metrics":` + metrics + `}`))
		if err != nil || report.Metrics != nil || report.Steps == nil || report.Steps.Done != 1 || report.Steps.Total != nil {
			t.Errorf("%s: report %+v, err %v; want the steps without metrics", name, report, err)
		}
	}
	for name, sample := range map[string]string{
		"negative step": `{"step":-1,"text":"x"}`,
		"fraction step": `{"step":1.5,"text":"x"}`,
		"long text":     `{"step":1,"text":"` + strings.Repeat("x", runcontrol.MaxProgressSampleChars+1) + `"}`,
		"long astral":   `{"step":1,"text":"` + strings.Repeat("😀", runcontrol.MaxProgressSampleChars/2+1) + `"}`,
		"null text":     `{"step":1,"text":null}`,
		"other key":     `{"step":1,"text":"x","more":1}`,
	} {
		report, err := ParseProgressReport(json.RawMessage(`{"epochs":{"done":2,"total":3},"sample":` + sample + `}`))
		if err != nil || report.Sample != nil || report.Epochs == nil {
			t.Errorf("%s: report %+v, err %v; want the epochs without a sample", name, report, err)
		}
	}
	for name, steps := range map[string]string{
		"done above total": `{"done":4,"total":3}`,
		"zero total":       `{"done":0,"total":0}`,
		"negative done":    `{"done":-1,"total":null}`,
	} {
		report, err := ParseProgressReport(json.RawMessage(`{"metrics":{"loss":1},"steps":` + steps + `}`))
		if err != nil || report.Steps != nil || report.Metrics["loss"] != 1 {
			t.Errorf("%s: report %+v, err %v; want the metrics without steps", name, report, err)
		}
	}
	report, err := ParseProgressReport(json.RawMessage(`{"sample":{"step":0,"text":"` + strings.Repeat("😀", runcontrol.MaxProgressSampleChars/2) + `"}}`))
	if err != nil || report.Sample == nil {
		t.Fatalf("a text of 512 UTF-16 code units: report %+v, err %v", report, err)
	}
}

func TestParseProgressReportRefusesNothingValid(t *testing.T) {
	for _, args := range []string{`null`, `[]`, `{}`, `{"metrics":{"Loss":1}}`, `{"steps":{"done":"1"}}`} {
		if _, err := ParseProgressReport(json.RawMessage(args)); err == nil {
			t.Errorf("%s: accepted", args)
		}
	}
}

func TestHostRPCGrantsProgressReportWithASink(t *testing.T) {
	spec := domain.Spec{WorkloadID: "workload"}
	action := contracts.ActionExecution{TaskID: "task", HostRPCMethods: []string{"logger.info"}}
	request := RPCRequest{ID: "r1", Method: "progress.report", Args: json.RawMessage(`{"metrics":{"loss":0.5}}`)}

	without, err := NewHostRPC(spec, action, t.TempDir(), HostRPCConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if response := without.Call(context.Background(), request); response.OK || !strings.Contains(response.Error, "not granted") {
		t.Fatalf("without a sink: %+v, want not granted", response)
	}

	var reports []ProgressReport
	with, err := NewHostRPC(spec, action, t.TempDir(), HostRPCConfig{Progress: func(report ProgressReport) { reports = append(reports, report) }})
	if err != nil {
		t.Fatal(err)
	}
	if response := with.Call(context.Background(), request); !response.OK || response.Value != nil {
		t.Fatalf("with a sink: %+v", response)
	}
	if len(reports) != 1 || reports[0].Metrics["loss"] != 0.5 {
		t.Fatalf("reports = %+v", reports)
	}
	if response := with.Call(context.Background(), RPCRequest{ID: "r2", Method: "progress.report", Args: json.RawMessage(`{"sample":{"step":-1,"text":"x"}}`)}); response.OK {
		t.Fatalf("nothing valid answered %+v", response)
	}
	if len(reports) != 1 {
		t.Fatalf("a refused report reached the sink: %+v", reports)
	}
}
