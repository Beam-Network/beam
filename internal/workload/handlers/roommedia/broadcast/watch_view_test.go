package broadcast

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func watchViewNode(t *testing.T) (*Node, func(revision int64)) {
	t.Helper()
	_, nodeKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	session := "mbrd_watch000000000000000000000"
	topology := &mc.Topology{SessionID: session, Epoch: 1, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(),
		View:  &mc.TopologyView{NodeID: "package-1"},
		Nodes: []mc.TopologyNode{{NodeID: "package-1", Role: mc.RolePackage, State: "active"}}}
	node, err := NewNode(&Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-1"},
		Details: Details{SessionID: session, NodeID: "package-1", Role: mc.RolePackage}, Topology: topology}, "worker-1", recSigner{nodeKey}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	apply := func(revision int64) {
		next := *topology
		next.Revision = revision
		if !node.Apply(&next) {
			t.Fatalf("revision %d not applied", revision)
		}
	}
	return node, apply
}

func cancelledWithin(ctx context.Context, limit time.Duration) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(limit):
		return false
	}
}

func TestWatchViewEndsOnARevisionAppliedBeforeItStarts(t *testing.T) {
	node, apply := watchViewNode(t)
	read := node.Topology().Revision
	apply(2)
	ctx, cancel := node.WatchView(context.Background(), func() bool { return node.Topology().Revision == read })
	defer cancel()
	if !cancelledWithin(ctx, 2*time.Second) {
		t.Fatal("the watch missed the revision applied before it started")
	}
}

func TestWatchViewEndsAtTheFirstRevisionKeepRefuses(t *testing.T) {
	node, apply := watchViewNode(t)
	ctx, cancel := node.WatchView(context.Background(), func() bool { return node.Topology().Revision < 3 })
	defer cancel()
	apply(2)
	if cancelledWithin(ctx, 200*time.Millisecond) {
		t.Fatal("the watch ended at a revision keep accepts")
	}
	apply(3)
	if !cancelledWithin(ctx, 2*time.Second) {
		t.Fatal("the watch did not end at the revision keep refuses")
	}
}
