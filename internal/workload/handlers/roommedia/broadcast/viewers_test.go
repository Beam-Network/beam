package broadcast

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlayersAreCountedByCredential(t *testing.T) {
	var viewers Viewers
	now := time.Now()
	if count := viewers.Players(now); count != 0 {
		t.Fatalf("%d players before any request", count)
	}
	for player := range 20 {
		access := HLSAccess{Nonce: fmt.Sprintf("nonce-%d", player), Identity: "guest"}

		for range 2 {
			request := httptest.NewRequest("GET", "/v1/hls/msn_test/source/playlist.m3u8", nil)
			viewers.Learn(ClientKey(request), access)
		}
	}
	viewers.Learn("child", HLSAccess{Child: "edge-enam-2"})
	if count := viewers.Players(now); count != 20 {
		t.Fatalf("%d players, want 20", count)
	}
	viewers.Learn("late", HLSAccess{Nonce: "nonce-late"})
	if count := viewers.Players(time.Now().Add(playerIdle + time.Second)); count != 0 {
		t.Fatalf("%d players after they stopped", count)
	}
}
