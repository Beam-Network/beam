package roommedia

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/roommediatest"
)

func TestSavedTopologyViewGuards(t *testing.T) {
	node := roommediatest.NewTranscode(t)
	offered := node.View(t, roommediatest.OfferRevision)
	now := time.Now()
	cases := []struct {
		name   string
		change func(view *mediacontracts.Topology)
		reason string
	}{
		{"newer", func(*mediacontracts.Topology) {}, ""},
		{"another session", func(view *mediacontracts.Topology) { view.SessionID = "msn_other000000000000000000000" }, "another session"},
		{"another node", packageView, "another node"},
		{"same revision", func(view *mediacontracts.Topology) { view.Revision = offered.Revision }, "not newer"},
		{"older revision", func(view *mediacontracts.Topology) { view.Revision = offered.Revision - 1 }, "not newer"},
		{"older epoch", func(view *mediacontracts.Topology) { view.Epoch = offered.Epoch - 1 }, "not newer"},
		{"expired", func(view *mediacontracts.Topology) {
			view.IssuedAtMS, view.ExpiresAtMS = now.Add(-time.Hour).UnixMilli(), now.Add(-time.Second).UnixMilli()
		}, "expired"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			state := &AttemptState{Dir: t.TempDir()}
			view := node.View(t, offered.Revision+1)
			test.change(view)
			if err := state.saveView(view); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(state.Dir, topologyStateFile))
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("saved view file: %v, %v", info, err)
			}
			loaded, err := state.loadView(offered, now)
			if test.reason == "" {
				if err != nil || loaded.Revision != offered.Revision+1 || loaded.SessionID != offered.SessionID {
					t.Fatalf("loadView = %+v, %v", loaded, err)
				}
				return
			}
			if loaded != nil || err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("loadView = %+v, %v; want ignored (%s)", loaded, err, test.reason)
			}
		})
	}
	state := &AttemptState{Dir: t.TempDir()}
	if _, err := state.loadView(offered, now); !errors.Is(err, errNoSavedView) {
		t.Fatalf("no saved view: %v", err)
	}
	if err := os.WriteFile(filepath.Join(state.Dir, topologyStateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded, err := state.loadView(offered, now); loaded != nil || err == nil || errors.Is(err, errNoSavedView) {
		t.Fatalf("a corrupt saved view: %+v, %v", loaded, err)
	}
	if loaded, err := (*AttemptState)(nil).loadView(offered, now); loaded != nil || !errors.Is(err, errNoSavedView) {
		t.Fatalf("no state directory: %+v, %v", loaded, err)
	}
}

func packageView(view *mediacontracts.Topology) {
	view.View = &mediacontracts.TopologyView{NodeID: "package-1"}
	nodes := view.Nodes[:0]
	for _, node := range view.Nodes {
		if node.Role != mediacontracts.RoleIngest {
			nodes = append(nodes, node)
		}
	}
	links := view.Links[:0]
	for _, link := range view.Links {
		if link.Child != "transcode-1" {
			links = append(links, link)
		}
	}
	view.Nodes, view.Links = nodes, links
}

type topologyFeed struct {
	views chan *mediacontracts.Topology
	once  sync.Once
}

func newTopologyFeed() *topologyFeed {
	return &topologyFeed{views: make(chan *mediacontracts.Topology, 1)}
}

func (f *topologyFeed) watch(string, uint64, uint64) (<-chan *mediacontracts.Topology, func()) {
	return f.views, func() { f.once.Do(func() { close(f.views) }) }
}

func TestResumedTranscodeStartsOnItsSavedView(t *testing.T) {
	node := roommediatest.NewTranscode(t)
	stateDir := t.TempDir()
	config := func(feed *topologyFeed) Config {
		config := testMediaConfig()
		config.StateDir, config.WatchTopology = stateDir, feed.watch
		return config
	}
	run := func(handler *Handler) (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := handler.Execute(ctx, node.Spec)
			done <- err
		}()
		return cancel, done
	}
	stop := func(cancel context.CancelFunc, done <-chan error) {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the cancelled node ended with %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the cancelled node did not end")
		}
	}

	firstFeed := newTopologyFeed()
	first := NewHandler(config(firstFeed))
	defer first.Close()
	cancel, done := run(first)
	firstFeed.views <- node.View(t, roommediatest.OfferRevision+1)
	waitFor(t, "the first run to pull its parent and start its encoder", func() bool {
		return node.Pulls() >= 1 && node.Encoders() >= 1
	})
	stop(cancel, done)
	_ = first.Close()

	pulls, encoders := node.Pulls(), node.Encoders()
	second := NewHandler(config(newTopologyFeed()))
	defer second.Close()
	cancel, done = run(second)
	defer cancel()
	waitFor(t, "the resumed run to pull its parent and start its encoder", func() bool {
		return node.Pulls() > pulls && node.Encoders() > encoders
	})
	stop(cancel, done)
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
