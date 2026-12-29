package broadcast

import (
	"testing"
	"time"
)

func TestSampleWindow(t *testing.T) {
	var window SampleWindow
	start := time.Unix(1_800_000_000, 0)
	if _, ok := window.Max(start); ok {
		t.Fatal("an empty window has a maximum")
	}
	if _, ok := window.Percentile(start, 0.95); ok {
		t.Fatal("an empty window has a p95")
	}

	for i := 1; i <= 20; i++ {
		window.Add(start.Add(time.Duration(i)*100*time.Millisecond), int64(i))
	}
	now := start.Add(2 * time.Second)
	if value, ok := window.Percentile(now, 0.95); !ok || value != 19 {
		t.Fatalf("p95 of 1..20 = %d, %v; want 19", value, ok)
	}
	if value, ok := window.Max(now); !ok || value != 20 {
		t.Fatalf("max of 1..20 = %d, %v; want 20", value, ok)
	}

	var single SampleWindow
	single.Add(start, 250)
	if value, ok := single.Percentile(start, 0.95); !ok || value != 250 {
		t.Fatalf("p95 of one sample = %d, %v", value, ok)
	}

	later := start.Add(time.Second + MetricsWindow + time.Millisecond)
	if value, ok := window.Percentile(later, 0.5); !ok || value != 15 {
		t.Fatalf("median of 11..20 = %d, %v; want 15", value, ok)
	}
	if _, ok := window.Max(start.Add(time.Hour)); ok {
		t.Fatal("samples older than the window still count")
	}

	var full SampleWindow
	for i := 0; i < maxWindowSamples+10; i++ {
		full.Add(start, int64(i))
	}
	if values := full.values(start); len(values) != maxWindowSamples || values[0] != 10 {
		t.Fatalf("a full window holds %d samples from %d", len(values), values[0])
	}
	if RoundMS(1499*time.Microsecond) != 1 || RoundMS(1500*time.Microsecond) != 2 || RoundMS(-time.Second) != 0 {
		t.Fatal("RoundMS rounds to the nearest millisecond, never below 0")
	}
}
