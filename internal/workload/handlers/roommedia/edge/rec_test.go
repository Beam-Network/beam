package edge

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

func TestRecordEdge(t *testing.T) {
	const recordingID = "mrec_edge0000000000000000000000"
	_, viewers, _ := ed25519.GenerateKey(rand.Reader)
	var mu sync.Mutex
	var asked []string
	parent := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mu.Lock()
		asked = append(asked, request.URL.Path+" "+request.Header.Get("Authorization"))
		mu.Unlock()
		if strings.HasSuffix(request.URL.Path, "/c9.sfr") {
			http.Error(response, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		_, _ = response.Write([]byte("BSF1-chunk-bytes"))
	}))
	t.Cleanup(parent.Close)
	project, secret, service := "mprj_test", strings.Repeat("ab", 32), "service-token-of-edge-1"
	topology := &mc.Topology{SchemaVersion: "media-topology/v1", SessionID: recordingID, ProjectID: &project, DeliveryProfile: mc.DeliveryVOD,
		Epoch: 1, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(), Protection: mc.TopologyProtection{Mode: "e2ee"},
		View:   &mc.TopologyView{NodeID: "edge-1"},
		Tokens: mc.TopologyTokens{Audience: mc.DefaultTokenAudience, Keys: []mc.TokenKey{{KeyID: "k1", PublicKey: mc.B64URL(viewers.Public().(ed25519.PublicKey))}}},
		Nodes: []mc.TopologyNode{{NodeID: "edge-1", Role: mc.RoleEdge, State: "active"},
			{NodeID: "package-1", Role: mc.RolePackage, State: "active", Endpoints: []mc.TopologyEndpoint{{Kind: "hls", URL: parent.URL + "/v1/hls/" + recordingID}}}},
		Links: []mc.TopologyLink{{Parent: "package-1", Child: "edge-1"}}}
	key, _ := usage.NewKey()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-edge", SessionID: recordingID, NodeID: "edge-1", WorkerID: "worker-1", Role: mc.RoleEdge,
		Features: func() (bool, bool) { return true, false }}, key)
	if err != nil {
		t.Fatal(err)
	}
	node, err := broadcast.NewNode(&broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-edge"},
		Details:  broadcast.Details{SessionID: recordingID, NodeID: "edge-1", Role: mc.RoleEdge, PlaybackSecret: &secret, ServiceToken: &service},
		Topology: topology}, "worker-1", reporter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	env := &broadcast.Env{Node: node, Usage: broadcast.NewUsage(reporter), Config: broadcast.Config{UpstreamInsecure: true}}
	role := &Role{env: env, node: node, cache: newCache("", 0, 64<<20), ctx: context.Background(), flights: map[string]*flight{},
		timeout: 10 * time.Second, players: broadcast.NewPlayers(reporter, node, "")}
	mint := func(nonce string) string {
		now := time.Now().Unix()
		token, err := mc.MintToken(mc.TokenClaims{Audience: mc.DefaultTokenAudience, KeyID: "k1", Project: project, Session: recordingID,
			Role: mc.RoleSubscribe, Identity: "viewer-" + nonce, IssuedAt: now - 1, Expires: now + 600, Nonce: nonce}, viewers)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	get := func(path, bearer string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/v1/rec/"+recordingID+"/"+path, nil)
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		role.serveRecord(recorder, request)
		return recorder
	}
	if response := get("g1/tracks/t_cam/c0.sfr", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("without a token: %d", response.Code)
	}
	if response := get("g1/master.m3u8", mint("nonce-viewer-0001")); response.Code != http.StatusNotFound {
		t.Fatalf("outside the recording: %d", response.Code)
	}
	first, second := mint("nonce-viewer-0001"), mint("nonce-viewer-0002")
	for _, token := range []string{first, second} {
		response := get("g1/tracks/t_cam/c0.sfr", token)
		if response.Code != http.StatusOK || response.Body.String() != "BSF1-chunk-bytes" ||
			response.Header().Get("Cache-Control") != broadcast.CacheImmutable {
			t.Fatalf("a chunk with a token: %d %q", response.Code, response.Body.String())
		}
	}
	if response := get("g1/tracks/t_cam/c9.sfr", first); response.Code != http.StatusNotFound {
		t.Fatalf("an object the parent does not hold: %d", response.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/v1/rec/" + recordingID + "/g1/tracks/t_cam/c0.sfr Bearer " + service,
		"/v1/rec/" + recordingID + "/g1/tracks/t_cam/c9.sfr Bearer " + service}
	if len(asked) != len(want) || asked[0] != want[0] || asked[1] != want[1] {
		t.Fatalf("the parent was asked %q, want %q: once per object, with the edge's service token", asked, want)
	}

	if hits, misses := role.lookups.hits.Load(), role.lookups.misses.Load(); hits != 1 || misses != 2 {
		t.Fatalf("cache_hits %d, cache_misses %d; want 1 and 2", hits, misses)
	}
}
