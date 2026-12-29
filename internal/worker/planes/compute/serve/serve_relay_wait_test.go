package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

type pendingServer struct {
	pending atomic.Int32
	mounts  atomic.Int32
}

func (s *pendingServer) Mount(string, string, time.Time, roomworkloads.MountHandler) (string, string, func(), error) {
	s.mounts.Add(1)
	if s.pending.Add(-1) >= 0 {
		return "", "", nil, roomworkloads.ErrRelayPending
	}
	return "https://relay.example:443", "fingerprint", func() {}, nil
}

func testMount(t *testing.T, scratch string) runseat.ServeMount {
	t.Helper()
	absolute, _ := filepath.Abs(scratch)
	digest := sha256.Sum256([]byte("ticket"))
	return runseat.ServeMount{SeatID: "seat-1", AttemptID: "attempt-1", TicketSHA256: hex.EncodeToString(digest[:]),
		ExpiresAt: time.Now().Add(time.Hour), Socket: filepath.Join(runseat.ServeSocketDirectory(absolute), "seat-1.sock")}
}

func TestServeMountWaitsForTheRelay(t *testing.T) {
	saved := relayPendingPoll
	relayPendingPoll = 5 * time.Millisecond
	defer func() { relayPendingPoll = saved }()
	scratch := t.TempDir()
	server := &pendingServer{}
	server.pending.Store(3)
	mounts, err := NewServeMounts(scratch, server)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := mounts.MountServe(context.Background(), testMount(t, scratch))
	if err != nil || reply.BaseURL != "https://relay.example:443" || server.mounts.Load() != 4 {
		t.Fatalf("mount %+v %v after %d tries", reply, err, server.mounts.Load())
	}

	never := &pendingServer{}
	never.pending.Store(1 << 30)
	mounts, _ = NewServeMounts(scratch, never)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := mounts.MountServe(ctx, testMount(t, scratch)); !errors.Is(err, roomworkloads.ErrRelayPending) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a mount without a relay: %v", err)
	}
}
