package lanes

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
)

type ruleCircuits struct {
	mu    sync.Mutex
	rule  circuit.LinkRule
	known bool
	dials atomic.Int64
}

func (c *ruleCircuits) set(rule circuit.LinkRule) {
	c.mu.Lock()
	c.rule, c.known = rule, true
	c.mu.Unlock()
}

func (c *ruleCircuits) LinkRule(string, string) (circuit.LinkRule, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rule, c.known
}

func (c *ruleCircuits) Dial(context.Context, string, string, circuit.OpenRequest) (*circuit.Conn, error) {
	c.dials.Add(1)
	return nil, errors.New("no peer answers")
}

func (c *ruleCircuits) AcceptFor(ctx context.Context, _, _ string) (*circuit.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestLaneHostFollowsTheLinkRule(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service := &ruleCircuits{}
	run := &workerRun{owner: &SeatLanes{nodeID: "node_a"}, run: "drun_rule", ctx: ctx, links: map[string]bool{}, planning: map[string]bool{},
		notes: map[string]bool{}}
	run.watchLink(service, "xch_rule", "node_b")
	run.watchLink(service, "xch_rule", "node_b")
	settle := func() { time.Sleep(3 * linkWatchPoll) }
	dialled := func(within time.Duration) bool {
		before := service.dials.Load()
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) {
			if service.dials.Load() > before {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}

	settle()
	if service.dials.Load() != 0 {
		t.Fatal("dialled before the plan named both Workers")
	}
	service.set(circuit.LinkWait)
	settle()
	if service.dials.Load() != 0 {
		t.Fatal("dialled while the other Worker dials")
	}
	service.set(circuit.LinkDial)
	if !dialled(3 * time.Second) {
		t.Fatal("no dial once this Worker became the dialler")
	}
	service.set(circuit.LinkWait)
	time.Sleep(circuitLinkRetryMax + 2*linkWatchPoll)
	if dialled(circuitLinkRetryMax + time.Second) {
		t.Fatal("still dialling after a new plan made the other Worker the dialler")
	}
	service.set(circuit.LinkDial)
	if !dialled(3 * time.Second) {
		t.Fatal("no dial when the rule came back")
	}
}
