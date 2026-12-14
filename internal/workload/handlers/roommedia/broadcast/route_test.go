package broadcast

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func hlsRoute(nodeID, role string) *Route {
	node := &Node{NodeID: nodeID, Role: role, SessionID: "msn_route", topology: &mc.Topology{}}
	return &Route{Kind: RouteHLS, SessionID: "msn_route", Node: node, Handler: http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte(nodeID))
	})}
}

func playlistCredential(t *testing.T, issuedMS int64) string {
	t.Helper()
	credential, err := mc.MintPlaybackCredential(make([]byte, 32), mc.PlaybackCredential{SessionID: "msn_route",
		Identity: "viewer-1", Nonce: "nonce-route-000000002", IssuedAtMS: issuedMS})
	if err != nil {
		t.Fatal(err)
	}
	return credential
}

func serve(router *Router, path string, header http.Header) (int, string) {
	request := httptest.NewRequest("GET", path, nil)
	for key, values := range header {
		request.Header[key] = values
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func TestRouterSendsPlayersOfADepartedNodeToTheDirectory(t *testing.T) {
	router := &Router{}
	router.Handle(hlsRoute("shield-1", mc.RoleShield))
	removeEdge := router.Handle(hlsRoute("edge-1", mc.RoleEdge))
	before := playlistCredential(t, time.Now().Add(-time.Second).UnixMilli())
	if status, body := serve(router, "/v1/hls/msn_route/r0/playlist.m3u8?pc="+before, nil); status != http.StatusOK || body != "edge-1" {
		t.Fatalf("before the edge left: %d %q, want the edge", status, body)
	}
	removeEdge()
	status, body := serve(router, "/v1/hls/msn_route/r0/playlist.m3u8?pc="+before, nil)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, `"draining"`) {
		t.Fatalf("a player admitted before the edge left: %d %s, want 503 draining", status, body)
	}
	after := playlistCredential(t, time.Now().Add(time.Second).UnixMilli())
	if status, body := serve(router, "/v1/hls/msn_route/r0/playlist.m3u8?pc="+after, nil); status != http.StatusOK || body != "shield-1" {
		t.Fatalf("a player admitted after the edge left: %d %q, want the shield", status, body)
	}
	if status, body := serve(router, "/v1/hls/msn_route/master.m3u8?token=x", nil); status != http.StatusOK || body != "shield-1" {
		t.Fatalf("a new player: %d %q, want the shield", status, body)
	}
	if status, body := serve(router, "/v1/hls/msn_route/r0/playlist.m3u8", http.Header{"Authorization": {"Bearer x"}}); status != http.StatusOK || body != "shield-1" {
		t.Fatalf("a child node: %d %q, want the shield", status, body)
	}
	if status, body := serve(router, "/v1/hls/msn_route/r0/seg_1.m4s?v=tag", nil); status != http.StatusOK || body != "shield-1" {
		t.Fatalf("a segment: %d %q, want the shield", status, body)
	}
}

func TestRouterKeepsPlayersWhenTheirNodeStays(t *testing.T) {
	router := &Router{}
	removeShield := router.Handle(hlsRoute("shield-1", mc.RoleShield))
	router.Handle(hlsRoute("edge-1", mc.RoleEdge))
	before := playlistCredential(t, time.Now().Add(-time.Second).UnixMilli())
	removeShield()
	if status, body := serve(router, "/v1/hls/msn_route/r0/playlist.m3u8?pc="+before, nil); status != http.StatusOK || body != "edge-1" {
		t.Fatalf("after the shield left: %d %q, want the edge", status, body)
	}

	alone := &Router{}
	alone.Handle(hlsRoute("shield-2", mc.RoleShield))
	if status, body := serve(alone, "/v1/hls/msn_route/r0/playlist.m3u8?pc="+before, nil); status != http.StatusOK || body != "shield-2" {
		t.Fatalf("a shield alone: %d %q, want the shield", status, body)
	}
}

func TestRouterForgetsASessionWithoutHLSNodes(t *testing.T) {
	router := &Router{}
	removeShield := router.Handle(hlsRoute("shield-1", mc.RoleShield))
	removeEdge := router.Handle(hlsRoute("edge-1", mc.RoleEdge))
	before := playlistCredential(t, time.Now().Add(-time.Second).UnixMilli())
	removeEdge()
	removeShield()
	if len(router.left) != 0 {
		t.Fatalf("left = %v after the session's last HLS node left", router.left)
	}
	router.Handle(hlsRoute("edge-2", mc.RoleEdge))
	if status, body := serve(router, "/v1/hls/msn_route/r0/playlist.m3u8?pc="+before, nil); status != http.StatusOK || body != "edge-2" {
		t.Fatalf("a node placed again: %d %q, want the edge", status, body)
	}
}
