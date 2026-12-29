package packager

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

func tagNode(t *testing.T) (*broadcast.Node, *broadcast.Env, *broadcast.Players) {
	t.Helper()
	secret, project := strings.Repeat("cd", 32), "mprj_test"
	topology := &mc.Topology{SessionID: "msn_tags", ProjectID: &project, Epoch: 1, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(),
		View: &mc.TopologyView{NodeID: "package-1"}, Nodes: []mc.TopologyNode{{NodeID: "package-1", Role: mc.RolePackage, State: "active"}},
		Packaging: &mc.TopologyPackaging{SegmentMS: 2000, PartMS: 500, DVRWindowS: 600},
		Ladder:    &mc.TranscodeLadder{GOPMS: 2000, Video: []mc.VideoRendition{{RenditionID: "1080p", Codec: "h264", Width: 1920, Height: 1080, FPSMax: 30, BitrateBPS: 5_000_000}}}}
	key, _ := usage.NewKey()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-1", SessionID: "msn_tags", NodeID: "package-1", WorkerID: "worker-1", Role: mc.RolePackage,
		Features: func() (bool, bool) { return true, false }}, key)
	if err != nil {
		t.Fatal(err)
	}
	node, err := broadcast.NewNode(&broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-1"},
		Details: broadcast.Details{SessionID: "msn_tags", NodeID: "package-1", Role: mc.RolePackage, PlaybackSecret: &secret}, Topology: topology}, "worker-1", reporter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return node, &broadcast.Env{Node: node, Usage: broadcast.NewUsage(reporter)}, broadcast.NewPlayers(reporter, node, "")
}

func checkTags(t *testing.T, name, body, tag string) {
	t.Helper()
	tagged := 0
	for _, line := range strings.Split(body, "\n") {
		object := line != "" && !strings.HasPrefix(line, "#") || strings.HasPrefix(line, "#EXT-X-MAP:") || strings.HasPrefix(line, "#EXT-X-PART:") ||
			strings.HasPrefix(line, "#EXT-X-PRELOAD-HINT:")
		if object != strings.Contains(line, "?v="+tag) || strings.Contains(line, "&v=") {
			t.Fatalf("%s: %s", name, line)
		}
		if object {
			tagged++
		}
	}
	if tagged == 0 {
		t.Fatalf("%s: no object URI\n%s", name, body)
	}
}

func TestPlaylistsCarryTheTag(t *testing.T) {
	node, env, players := tagNode(t)
	credential, err := mc.MintPlaybackCredential(node.PlaybackSecret(), mc.PlaybackCredential{SessionID: node.SessionID, Identity: "user-1",
		Nonce: "nonce-player-0001", IssuedAtMS: time.Now().UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	tag := mc.PlaybackTag(node.PlaybackSecret(), "nonce-player-0001")
	rend := newRendition("1080p", true, 2000, 500, 600, 6, t.TempDir(), nil)
	feed(t, rend, 60)
	role := &Role{env: env, node: node, renditions: map[string]*rendition{"1080p": rend}, order: []*rendition{rend}, players: players, maxPart: 12}
	get := func(handler func(http.ResponseWriter, *http.Request), query string) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler(recorder, httptest.NewRequest(http.MethodGet, "/v1/hls/msn_tags/1080p/playlist.m3u8?pc="+credential+query, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%d %s", recorder.Code, recorder.Body)
		}
		return recorder.Body.String()
	}
	full := get(role.serve, "")
	if strings.Count(full, "#EXTINF:") < 50 || !strings.Contains(full, "#EXT-X-PRELOAD-HINT:") || !strings.Contains(full, "#EXT-X-PART:") {
		t.Fatalf("not the DVR window:\n%s", full)
	}
	checkTags(t, "dvr", full, tag)
	delta := get(role.serve, "&_HLS_skip=YES")
	if !strings.Contains(delta, "#EXT-X-SKIP:") {
		t.Fatalf("not a delta update:\n%s", delta)
	}
	checkTags(t, "delta", delta, tag)
	vod := &vodRole{env: env, node: node, renditions: []string{"1080p"}, players: players,
		playlists: map[string][]byte{"1080p": vodPlaylist(1, []vodEntry{{uri: "g1/seg_1.m4s", init: "g1/init_0123456789abcdef.mp4", duration: 2},
			{uri: "g2/seg_9.m4s", init: "g2/init_fedcba9876543210.mp4", duration: 2, discontinuity: true}}, true)}}
	checkTags(t, "vod", get(vod.serve, ""), tag)
	if strings.Contains(string(vod.playlists["1080p"]), "v=") {
		t.Fatal("the shared playlist was tagged")
	}
}
