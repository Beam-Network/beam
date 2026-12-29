package roomworkloads

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func TestUsageReportRefusedByARestartedRuntimeIsResentInOrder(t *testing.T) {
	manager := &Manager{now: time.Now, mediaNodes: newMediaNodes(nil, time.Now)}
	upstream := manager.mediaNodes.upstream
	for _, sequence := range []string{"8", "9"} {
		message := MediaMessage{Type: "media_usage_report", Payload: json.RawMessage(`{"sequence":` + sequence + `}`),
			expires: time.Now().Add(MediaUsageReportMaxAge), periodStart: time.Now(), describe: "edge-enam-1 sequence " + sequence}
		if err := upstream.enqueue("usage\x00edge-enam-1", "worker-edge-1", true, message); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var sent []string
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	send := func(_ context.Context, _ string, payload json.RawMessage) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, string(payload))
		switch len(sent) {
		case 1:

			return &MediaRefusal{Type: "media_usage_report", Reason: "orchestrator_not_registered", Transient: true}
		case 3:
			close(done)
		}
		return nil
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		manager.ForwardMediaUpstream(ctx, send, func(error) bool { return false })
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("reports not resent: %v", sent)
	}
	cancel()

	<-stopped
	mu.Lock()
	defer mu.Unlock()
	want := []string{`{"sequence":8}`, `{"sequence":8}`, `{"sequence":9}`}
	if len(sent) != len(want) {
		t.Fatalf("sent %v, want %v", sent, want)
	}
	for index := range want {
		if sent[index] != want[index] {
			t.Fatalf("sent %v, want %v", sent, want)
		}
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if upstream.bytes != 0 || len(upstream.lanes) != 0 {
		t.Fatalf("upstream still holds %d bytes in %d lanes", upstream.bytes, len(upstream.lanes))
	}
}

func TestUsageReportRefusedForGoodIsDropped(t *testing.T) {
	manager := &Manager{now: time.Now, mediaNodes: newMediaNodes(nil, time.Now)}
	upstream := manager.mediaNodes.upstream
	message := MediaMessage{Type: "media_usage_report", Payload: json.RawMessage(`{"sequence":8}`),
		expires: time.Now().Add(MediaUsageReportMaxAge), periodStart: time.Now(), describe: "sequence 8"}
	if err := upstream.enqueue("usage\x00edge-enam-1", "worker-edge-1", true, message); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	calls := make(chan struct{}, 8)
	send := func(context.Context, string, json.RawMessage) error {
		calls <- struct{}{}
		return &MediaRefusal{Type: "media_usage_report", Reason: "period_invalid"}
	}
	go manager.ForwardMediaUpstream(ctx, send, func(error) bool { return false })
	<-calls
	deadline := time.Now().Add(2 * time.Second)
	for {
		upstream.mu.Lock()
		empty := len(upstream.lanes) == 0
		upstream.mu.Unlock()
		if empty {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refused report kept in its lane")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(calls) != 0 {
		t.Fatalf("a final refusal was sent again")
	}
}
