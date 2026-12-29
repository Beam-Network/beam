package broadcast

import (
	"testing"
	"time"
)

func TestNormalizeClampsPublisherGrace(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{0: 30 * time.Second, 10 * time.Second: 10 * time.Second, time.Minute: 30 * time.Second} {
		config := Config{WorkerID: "worker-1", PublisherReconnectGrace: in}
		if err := config.Normalize(); err != nil {
			t.Fatal(err)
		}
		if config.PublisherReconnectGrace != want {
			t.Errorf("grace %s normalized to %s, want %s", in, config.PublisherReconnectGrace, want)
		}
	}
}
