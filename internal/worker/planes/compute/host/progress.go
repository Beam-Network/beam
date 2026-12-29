package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

type ProgressReport struct {
	Steps   *runcontrol.ProgressCount
	Epochs  *runcontrol.ProgressCount
	Metrics map[string]float64
	Sample  *runcontrol.ProgressSample
}

const maxSafeInteger = 1<<53 - 1

func ParseProgressReport(args json.RawMessage) (ProgressReport, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil {
		return ProgressReport{}, errors.New("progress.report takes an object {steps?, epochs?, metrics?, sample?}")
	}
	report := ProgressReport{
		Steps: progressCount(fields["steps"]), Epochs: progressCount(fields["epochs"]),
		Metrics: progressMetrics(fields["metrics"]), Sample: progressSample(fields["sample"]),
	}
	if report.Steps == nil && report.Epochs == nil && report.Metrics == nil && report.Sample == nil {
		return ProgressReport{}, errors.New("progress.report carries no valid steps, epochs, metrics or sample")
	}
	return report, nil
}

func progressCount(raw json.RawMessage) *runcontrol.ProgressCount {
	fields, ok := jsonObject(raw, "done", "total")
	if !ok {
		return nil
	}
	done, ok := jsonInteger(fields["done"])
	if !ok {
		return nil
	}
	count := &runcontrol.ProgressCount{Done: done}
	if total, present := fields["total"]; present && !bytes.Equal(bytes.TrimSpace(total), []byte("null")) {
		value, ok := jsonInteger(total)
		if !ok {
			return nil
		}
		count.Total = &value
	}
	if !runcontrol.ValidProgressCount(count) {
		return nil
	}
	return count
}

func progressMetrics(raw json.RawMessage) map[string]float64 {
	fields, ok := jsonObject(raw)
	if !ok {
		return nil
	}
	metrics := make(map[string]float64, len(fields))
	for name, value := range fields {
		number, ok := jsonNumber(value)
		if !ok {
			return nil
		}
		metrics[name] = number
	}
	if !runcontrol.ValidProgressMetrics(metrics) {
		return nil
	}
	return metrics
}

func progressSample(raw json.RawMessage) *runcontrol.ProgressSample {
	fields, ok := jsonObject(raw, "step", "text")
	if !ok {
		return nil
	}
	step, ok := jsonInteger(fields["step"])
	text := bytes.TrimSpace(fields["text"])
	if !ok || len(text) == 0 || text[0] != '"' {
		return nil
	}
	sample := &runcontrol.ProgressSample{Step: step}
	if json.Unmarshal(text, &sample.Text) != nil || !runcontrol.ValidProgressSample(sample) {
		return nil
	}
	return sample
}

func jsonObject(raw json.RawMessage, keys ...string) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	if len(keys) > 0 {
		for key := range fields {
			known := false
			for _, allowed := range keys {
				known = known || key == allowed
			}
			if !known {
				return nil, false
			}
		}
	}
	return fields, true
}

func jsonNumber(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return 0, false
	}
	var number float64
	if json.Unmarshal(trimmed, &number) != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}
	return number, true
}

func jsonInteger(raw json.RawMessage) (int64, bool) {
	number, ok := jsonNumber(raw)
	if !ok || number != math.Trunc(number) || math.Abs(number) > maxSafeInteger {
		return 0, false
	}
	return int64(number), true
}
