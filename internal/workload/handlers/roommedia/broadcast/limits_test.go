package broadcast

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func playerRequest(address string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/v1/hls/msn_test/source/playlist.m3u8", nil)
	request.RemoteAddr = address
	request.Header.Set("User-Agent", "Mozilla/5.0 (same browser)")
	return request
}

func TestHoldsArePerPlayerBehindOneAddress(t *testing.T) {
	var holds HoldLimiter
	request := playerRequest("198.51.100.7:4000")
	var releases []func()
	for player := range 100 {
		access := HLSAccess{Nonce: fmt.Sprintf("nonce-%d", player)}
		for range 4 {
			release, ok := holds.Acquire(HolderOf(request, access))
			if !ok {
				t.Fatalf("player %d refused", player)
			}
			releases = append(releases, release)
		}
	}

	access := HLSAccess{Nonce: "nonce-0"}
	for held := 4; held < heldPerPlayer; held++ {
		if _, ok := holds.Acquire(HolderOf(playerRequest(fmt.Sprintf("203.0.113.%d:1", held)), access)); !ok {
			t.Fatalf("held request %d refused", held)
		}
	}
	if _, ok := holds.Acquire(HolderOf(request, access)); ok {
		t.Fatal("a player held more than its bound")
	}
	for _, release := range releases {
		release()
		release()
	}
	if holds.total != heldPerPlayer-4 {
		t.Fatalf("held %d requests after the releases", holds.total)
	}
}

func TestHoldsWithoutACredentialAreBoundedByAddress(t *testing.T) {
	var holds HoldLimiter
	for held := range heldPerAddress {
		if _, ok := holds.Acquire(HolderOf(playerRequest("198.51.100.7:4000"), HLSAccess{})); !ok {
			t.Fatalf("held request %d refused", held)
		}
	}
	if _, ok := holds.Acquire(HolderOf(playerRequest("198.51.100.7:4001"), HLSAccess{})); ok {
		t.Fatal("an address held more than its bound")
	}
	if _, ok := holds.Acquire(HolderOf(playerRequest("203.0.113.9:4000"), HLSAccess{})); !ok {
		t.Fatal("another address was refused")
	}
}

func TestHoldsAreBoundedByTheNode(t *testing.T) {
	var holds HoldLimiter
	request := playerRequest("198.51.100.7:4000")
	for held := range heldPerNode {
		if _, ok := holds.Acquire(HolderOf(request, HLSAccess{Nonce: fmt.Sprintf("nonce-%d", held)})); !ok {
			t.Fatalf("held request %d refused", held)
		}
	}
	if _, ok := holds.Acquire(HolderOf(request, HLSAccess{Child: "edge-enam-1"})); ok {
		t.Fatal("the node held more than its bound")
	}
}
