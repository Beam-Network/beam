package fanout

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestEngineReadsGroupOnceBoundsBranchesAndResumes(t *testing.T) {
	driver := &testDriver{}
	engine, err := NewFanoutEngine(Config{MaxConcurrentBranches: 3, QueueDepth: 2}, driver)
	if err != nil {
		t.Fatal(err)
	}
	branches := make([]int, 12)
	for index := range branches {
		branches[index] = index
	}
	result, err := engine.Run(context.Background(), "source", branches, map[string]int{"branch-0": 0}, Lifecycle[int, int]{})
	if err != nil {
		t.Fatal(err)
	}
	if driver.reads.Load() != 1 || driver.deliveries.Load() != 11 || len(result.Branches) != 12 {
		t.Fatalf("reads=%d deliveries=%d results=%d", driver.reads.Load(), driver.deliveries.Load(), len(result.Branches))
	}
	if driver.maximum.Load() > 3 {
		t.Fatalf("fanout exceeded branch limit: %d", driver.maximum.Load())
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := engine.Run(cancelled, "source", []int{20}, nil, Lifecycle[int, int]{}); err == nil {
		t.Fatal("expected cancellation to stop fanout")
	}
}

type testDriver struct {
	reads, deliveries atomic.Int32
	active, maximum   atomic.Int32
}

func (d *testDriver) BranchID(branch int) string { return fmt.Sprintf("branch-%d", branch) }
func (d *testDriver) GroupKey(int) string        { return "shared-source" }
func (d *testDriver) Read(context.Context, string, int) ([]byte, error) {
	d.reads.Add(1)
	return []byte("payload"), nil
}
func (d *testDriver) Deliver(ctx context.Context, branch int, _ []byte) (int, error) {
	active := d.active.Add(1)
	defer d.active.Add(-1)
	for maximum := d.maximum.Load(); active > maximum && !d.maximum.CompareAndSwap(maximum, active); maximum = d.maximum.Load() {
	}
	d.deliveries.Add(1)
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(time.Millisecond):
		return branch, nil
	}
}
