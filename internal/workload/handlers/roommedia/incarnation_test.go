package roommedia

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/roommediatest"
)

type eventFleet struct {
	announced bool

	mu     sync.Mutex
	events []mediacontracts.SessionEvent
}

func (f *eventFleet) SendSessionEvent(event mediacontracts.SessionEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
	return nil
}

func (f *eventFleet) SendSessionEventWait(_ context.Context, event mediacontracts.SessionEvent, _ time.Duration) error {
	return f.SendSessionEvent(event)
}

func (f *eventFleet) SendUsageReport(mediacontracts.UsageReportMessage) error { return nil }
func (f *eventFleet) ReportNodeLoad(string, mediacontracts.NodeLoad)          {}
func (f *eventFleet) ForgetNode(string)                                       {}
func (f *eventFleet) EnsureHost(string, string) error                         { return nil }
func (f *eventFleet) EdgeHostname() string                                    { return "" }
func (f *eventFleet) Capacity() *mediacontracts.WorkerCapacity                { return nil }
func (f *eventFleet) NodeIncarnation() bool                                   { return f.announced }
func (f *eventFleet) recorded() []mediacontracts.SessionEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mediacontracts.SessionEvent(nil), f.events...)
}

func TestNodeProcessAnnouncesItsIncarnation(t *testing.T) {
	node := roommediatest.NewTranscode(t)
	stateDir := t.TempDir()
	run := func(fleet *eventFleet) []mediacontracts.SessionEvent {
		t.Helper()
		feed := newTopologyFeed()
		feed.views <- node.View(t, roommediatest.OfferRevision+1)
		config := testMediaConfig()
		config.StateDir, config.WatchTopology, config.Fleet = stateDir, feed.watch, fleet
		encoders := node.Encoders()
		handler := NewHandler(config)
		defer handler.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := handler.Execute(ctx, node.Spec)
			done <- err
		}()
		waitFor(t, "the node to start its encoder", func() bool { return node.Encoders() > encoders })
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled node ended with %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the cancelled node did not end")
		}
		return fleet.recorded()
	}
	incarnation := func(events []mediacontracts.SessionEvent) string {
		t.Helper()
		if len(events) == 0 {
			t.Fatal("no session event")
		}
		first := events[0]
		if err := mediacontracts.ValidateSessionEvent(first); err != nil {
			t.Fatalf("invalid first event: %v", err)
		}
		body, err := mediacontracts.DecodeSessionEventBody(first.Event)
		started, ok := body.(*mediacontracts.NodeStartedBody)
		if err != nil || !ok {
			t.Fatalf("the first event is %s, not node_started", first.Event)
		}
		for _, event := range events[1:] {
			if body, _ := mediacontracts.DecodeSessionEventBody(event.Event); body != nil {
				if _, again := body.(*mediacontracts.NodeStartedBody); again {
					t.Fatal("node_started sent twice by one process")
				}
			}
		}
		return started.IncarnationID
	}

	if events := run(&eventFleet{}); len(events) != 0 {
		t.Fatalf("not announced, yet %d events were sent", len(events))
	}
	first := incarnation(run(&eventFleet{announced: true}))
	second := incarnation(run(&eventFleet{announced: true}))
	if first == second {
		t.Fatalf("a restarted process announced the same incarnation %s", first)
	}
}
