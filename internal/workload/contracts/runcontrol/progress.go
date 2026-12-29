package runcontrol

import (
	"math"
	"regexp"
)

var ProgressMetricName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func ValidProgressCount(count *ProgressCount) bool {
	if count == nil || count.Done < 0 || count.Done > maxSafeInteger {
		return false
	}
	return count.Total == nil || (*count.Total >= 1 && *count.Total <= maxSafeInteger && count.Done <= *count.Total)
}

func ValidProgressMetrics(metrics map[string]float64) bool {
	if len(metrics) < 1 || len(metrics) > MaxProgressMetrics {
		return false
	}
	for name, value := range metrics {
		if !ProgressMetricName.MatchString(name) || math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

func ValidProgressSample(sample *ProgressSample) bool {
	return sample != nil && sample.Step >= 0 && sample.Step <= maxSafeInteger && utf16Length(sample.Text) <= MaxProgressSampleChars
}
