package resources

import (
	"errors"
	"testing"

	workload "github.com/Beam-Network/beam/internal/workload/domain"
)

func TestGovernorReserveCommitRelease(t *testing.T) {
	governor, err := NewGovernor(workload.Resources{MemoryBytes: 1024, BandwidthMbps: 100})
	if err != nil {
		t.Fatal(err)
	}
	required := workload.Resources{MemoryBytes: 256, BandwidthMbps: 40}
	if err := governor.Reserve("work/attempt", required); err != nil {
		t.Fatal(err)
	}
	if err := governor.Reserve("work/attempt", required); err != nil {
		t.Fatalf("idempotent reserve failed: %v", err)
	}
	if err := governor.Commit("work/attempt"); err != nil {
		t.Fatal(err)
	}
	snapshot := governor.Snapshot()
	if snapshot.Available.MemoryBytes != 768 || snapshot.Available.BandwidthMbps != 60 {
		t.Fatalf("unexpected available resources: %+v", snapshot.Available)
	}
	if snapshot.Committed != 1 {
		t.Fatalf("committed reservations = %d, want 1", snapshot.Committed)
	}
	if !governor.Release("work/attempt") {
		t.Fatal("reservation was not released")
	}
	if got := governor.Snapshot().Available; got != (workload.Resources{MemoryBytes: 1024, BandwidthMbps: 100}) {
		t.Fatalf("resources after release = %+v", got)
	}
}

func TestGovernorRejectsOvercommit(t *testing.T) {
	governor, err := NewGovernor(workload.Resources{MemoryBytes: 100})
	if err != nil {
		t.Fatal(err)
	}
	if err := governor.Reserve("a", workload.Resources{MemoryBytes: 80}); err != nil {
		t.Fatal(err)
	}
	err = governor.Reserve("b", workload.Resources{MemoryBytes: 30})
	if !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("error = %v, want insufficient capacity", err)
	}
}
