package sfu

import (
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func switches(targets []int, perMinute int) (total int, busy []int) {
	perRun := int(time.Minute / allocationInterval)
	counts := map[int]int{}
	for index := 1; index < len(targets); index++ {
		if targets[index] != targets[index-1] {
			total++
			counts[index/perRun]++
		}
	}
	for minute, count := range counts {
		if count > perMinute {
			busy = append(busy, minute)
		}
	}
	slices.Sort(busy)
	return total, busy
}

func TestNoisyEstimateDoesNotFlapLayers(t *testing.T) {
	for _, start := range []struct {
		name     string
		estimate int64
	}{{"from 320 px", 1_000_000}, {"from 160 px", 200_000}} {
		t.Run(start.name, func(t *testing.T) {
			f := newAllocFixture(t)
			f.run(start.estimate, time.Second)
			f.targets = nil
			random := rand.New(rand.NewPCG(4, 2026))
			for end := f.now.Add(10 * time.Minute); f.now.Before(end); {
				estimate := 280_000 + random.Int64N(170_001)
				hold := allocationInterval * time.Duration(1+random.IntN(4))
				f.run(estimate, hold)
			}
			total, busy := switches(f.targets, 1)
			if f.paused() {
				t.Fatal("a 280-450 kbit/s estimate paused the video")
			}
			if total > 2 || len(busy) > 0 {
				t.Fatalf("%d layer switches in 10 minutes of a 280-450 kbit/s estimate (minutes with more than one: %v)", total, busy)
			}
			if spatial, temporal := f.target(); spatial != 1 || temporal != 2 {
				t.Fatalf("after 10 minutes: s%dt%d, want the 320 px layer whole", spatial, temporal)
			}
		})
	}
}

func TestShallowDipKeepsTheLayerUntilTheSmoothedEstimateFalls(t *testing.T) {
	f := newAllocFixture(t)
	f.run(1_000_000, time.Second)
	f.run(400_000, 15*time.Second)
	need := int64(240_000 + 35_000)
	dip := need * 85 / 100
	if spatial, temporal := f.run(dip, 2*time.Second); spatial != 1 || temporal != 2 {
		t.Fatalf("a 2 s dip to 0.85 x what the layer needs: s%dt%d, want s1t2 kept", spatial, temporal)
	}
	f.targets = nil
	f.run(dip, 15*time.Second)
	if spatial, temporal := f.target(); spatial != 0 || temporal != 2 {
		t.Fatalf("15 s more at %d bit/s: s%dt%d, want the 160 px layer whole", dip, spatial, temporal)
	}
	downgradedAfter := time.Duration(0)
	for index, target := range f.targets {
		if target == 0 {
			downgradedAfter = time.Duration(index+1) * allocationInterval
			break
		}
	}

	if downgradedAfter < 2*time.Second || downgradedAfter > 2*time.Second+pauseAfter+3*time.Second {
		t.Fatalf("downgraded %s into the sustained dip, want once the smoothed estimate fell below the layer", downgradedAfter)
	}
	if !f.logged("kept=true") {
		t.Fatalf("no kept level logged: %v", f.logs)
	}

	g := newAllocFixture(t)
	g.run(1_000_000, time.Second)
	g.run(400_000, 15*time.Second)
	g.conn.loss.Store(math.Float64bits(0.2))
	if spatial, _ := g.run(dip, allocationInterval); spatial != 0 {
		t.Fatalf("the same dip with 20 %% loss: spatial %d, want the 160 px layer at once", spatial)
	}

	h := newAllocFixture(t)
	h.run(1_000_000, time.Second)
	h.run(400_000, 15*time.Second)
	h.conn.loss.Store(math.Float64bits(0.06))
	h.run(dip, allocationInterval)
	h.conn.loss.Store(0)
	if spatial, temporal := h.run(dip, time.Second); spatial != 1 || temporal != 2 {
		t.Fatalf("a 6 %% loss spike: s%dt%d, want the layer kept", spatial, temporal)
	}
	h.conn.loss.Store(math.Float64bits(0.03))
	h.targets = nil
	h.run(dip, 6*time.Second)
	left := -1
	for index, target := range h.targets {
		if target == 0 {
			left = index
			break
		}
	}
	if left < 0 || time.Duration(left+1)*allocationInterval > 4*time.Second {
		t.Fatalf("3 %% loss sustained: left the 320 px layer after %d runs (targets %v), want within 4 s", left+1, h.targets)
	}
	if !h.logged("reason=loss") {
		t.Fatal("the loss downgrade is not logged with reason=loss")
	}
}

func TestRepeatedDeepDipsBackOffUpgrades(t *testing.T) {
	f := newAllocFixture(t)
	f.run(450_000, time.Second)
	f.targets = nil
	for range 30 {
		f.run(450_000, 9*time.Second)
		f.run(gccMinBitrate, time.Second)
	}
	if f.paused() {
		t.Fatal("1 s dips paused the video")
	}

	total, busy := switches(f.targets, 2*int(time.Minute/flapWindow))
	if total > 25 || len(busy) > 1 || len(busy) == 1 && busy[0] != 0 {
		t.Fatalf("%d layer switches in 5 minutes of a dip every 10 s (minutes with more than four: %v)", total, busy)
	}
	state := f.conn.allocStates[f.video]
	if state == nil || state.upgradeDwell() < 4*upgradeAfter {
		t.Fatalf("dwell after repeated undone upgrades: %v, want it backed off", state)
	}
	if spatial, temporal := f.run(450_000, flapWindow+upgradeAfter); spatial != 1 || temporal != 2 {
		t.Fatalf("dips over: s%dt%d after %s, want the 320 px layer back", spatial, temporal, flapWindow+upgradeAfter)
	}

	f.run(450_000, flapWindow)
	f.run(gccMinBitrate, time.Second)
	if got := f.conn.allocStates[f.video].upgradeDwell(); got != upgradeAfter {
		t.Fatalf("dwell after a downgrade of a level that lasted: %s, want %s", got, upgradeAfter)
	}
}

func TestReceiverKeyframeRequestsAreLimited(t *testing.T) {
	f := newAllocFixture(t)
	set := func(current, target int) {
		f.video.mu.Lock()
		defer f.video.mu.Unlock()
		f.video.current, f.video.target = current, target
	}
	set(1, 1)
	passed := 0
	for index := range 20 {
		if f.video.receiverKeyframeRequest(f.now.Add(time.Duration(index) * 50 * time.Millisecond)) {
			passed++
		}
	}
	if passed != 1 {
		t.Fatalf("20 PLIs in 1 s: %d passed on, want 1", passed)
	}
	if !f.video.receiverKeyframeRequest(f.now.Add(receiverKeyframeInterval + 50*time.Millisecond)) {
		t.Fatal("a PLI after the interval was not passed on")
	}
	set(1, 0)
	if f.video.receiverKeyframeRequest(f.now.Add(10 * receiverKeyframeInterval)) {
		t.Fatal("a PLI during a layer switch was passed on")
	}
	set(-1, -1)
	if f.video.receiverKeyframeRequest(f.now.Add(20 * receiverKeyframeInterval)) {
		t.Fatal("a PLI on a paused slot was passed on")
	}

	if got := f.video.takeSuppressedKeyframes(); got != 21 {
		t.Fatalf("suppressed PLIs counted: %d, want 21", got)
	}
	if got := f.video.takeSuppressedKeyframes(); got != 0 {
		t.Fatalf("suppressed PLIs after taking them: %d, want 0", got)
	}
}

func TestLayerDecisionLogsKeepAndDwell(t *testing.T) {
	f := newAllocFixture(t)
	f.run(1_000_000, time.Second)
	f.run(gccMinBitrate, time.Second)
	check := func(event string, fields ...string) {
		t.Helper()
		for _, line := range f.logs {
			if strings.Contains(line, event) {
				for _, field := range fields {
					if !strings.Contains(line, field) {
						t.Fatalf("%s line without %s: %s", event, field, line)
					}
				}
				return
			}
		}
		t.Fatalf("no %s logged: %v", event, f.logs)
	}
	check("layer event=switch", "reason=deep", "kept=", "smoothed_bps=", "dwell=")
	check("bwe event=", "smoothed_bps=", "kept=", "plis_suppressed=")
}

func TestBackedOffSlotRecoversOnANoisyEstimate(t *testing.T) {
	var took []time.Duration
	for seed := range uint64(20) {
		f := newAllocFixture(t)
		f.run(450_000, time.Second)
		for f.conn.allocStates[f.video].upgradeDwell() < 4*upgradeAfter {
			f.run(450_000, 9*time.Second)
			f.run(gccMinBitrate, time.Second)
		}

		state := f.conn.allocStates[f.video]
		state.dwell, state.dwellAt = upgradeBackoffMax, f.now
		if spatial, _ := f.target(); spatial != 0 {
			t.Fatalf("seed %d: after the dips spatial %d, want the 160 px layer", seed, spatial)
		}
		random := rand.New(rand.NewPCG(seed, 2026))
		start := f.now
		for spatial, temporal := f.target(); spatial != 1 || temporal != 2; spatial, temporal = f.target() {
			if f.now.Sub(start) > 10*time.Minute {
				t.Fatalf("seed %d: still on s%dt%d 10 minutes after the link recovered", seed, spatial, temporal)
			}
			f.run(280_000+random.Int64N(170_001), allocationInterval*time.Duration(1+random.IntN(4)))
		}
		took = append(took, f.now.Sub(start))
	}
	slices.Sort(took)

	if limit := 2*flapWindow + 10*time.Second; took[len(took)-1] > limit {
		t.Fatalf("back on the 320 px layer up to %s after the link recovered (of 20: %v), want at most %s", took[len(took)-1], took, limit)
	}
	t.Logf("back on the 320 px layer after the longest wait: median %s, worst %s", took[len(took)/2], took[len(took)-1])
}

func TestCappedLayerIsNotAFlap(t *testing.T) {
	f := newAllocFixture(t)
	f.run(1_000_000, time.Second)
	setCap := func(spatial int) {
		f.video.mu.Lock()
		defer f.video.mu.Unlock()
		f.video.prefs.maxSpatial = spatial
	}
	setCap(0)
	if spatial, temporal := f.run(1_000_000, allocationInterval); spatial != 0 || temporal != 2 {
		t.Fatalf("capped at 160 px: s%dt%d", spatial, temporal)
	}
	state := f.conn.allocStates[f.video]
	if state.reason != "options" || state.upgradeDwell() != upgradeAfter {
		t.Fatalf("cap: reason %q dwell %s, want options and %s", state.reason, state.upgradeDwell(), upgradeAfter)
	}
	setCap(-1)
	if spatial, _ := f.run(1_000_000, upgradeAfter); spatial != 0 {
		t.Fatalf("cap lifted: spatial %d before upgradeAfter, want the wait", spatial)
	}
	if spatial, _ := f.run(1_000_000, 2*allocationInterval); spatial != 1 {
		t.Fatalf("cap lifted: spatial %d after upgradeAfter, want 1", spatial)
	}
	if !f.logged("reason=options") || !f.logged("reason=upgrade") {
		t.Fatalf("reasons not logged: %v", f.logs)
	}
}
