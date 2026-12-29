package packager

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

func TestRecordVODServesTheRecording(t *testing.T) {
	const recordingID = "mrec_vod00000000000000000000000"
	prefix := "media/mprj_test/msn_live/" + recordingID + "/"
	_, viewers, _ := ed25519.GenerateKey(rand.Reader)
	project, generations, secret := "mprj_test", int64(2), strings.Repeat("ef", 32)
	topology := &mc.Topology{SchemaVersion: "media-topology/v1", SessionID: recordingID, ProjectID: &project, DeliveryProfile: mc.DeliveryVOD,
		Epoch: 1, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(), Protection: mc.TopologyProtection{Mode: "e2ee"},
		Tokens: mc.TopologyTokens{Audience: mc.DefaultTokenAudience, Keys: []mc.TokenKey{{KeyID: "k1", PublicKey: mc.B64URL(viewers.Public().(ed25519.PublicKey))}}},
		View:   &mc.TopologyView{NodeID: "package-1"}, Nodes: []mc.TopologyNode{{NodeID: "package-1", Role: mc.RolePackage, State: "active"}}}
	key, _ := usage.NewKey()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-vod", SessionID: recordingID, NodeID: "package-1", WorkerID: "worker-1",
		Role: mc.RolePackage, Features: func() (bool, bool) { return true, false }}, key)
	if err != nil {
		t.Fatal(err)
	}
	node, err := broadcast.NewNode(&broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-vod"},
		Details: broadcast.Details{SessionID: recordingID, NodeID: "package-1", Role: mc.RolePackage, PlaybackSecret: &secret,
			Recording: &mc.NodeRecording{RecordingID: recordingID, BucketPrefix: prefix, Generations: &generations}}, Topology: topology},
		"worker-1", reporter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := broadcast.OpenBucket(broadcast.BucketConfig{URL: "file://" + t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	chunk := mc.EncodeSFrameChunk([]mc.SFrameChunkRecord{{AtUS: 1, Frame: []byte{0x10, 0xa5, 0xa5}}})
	if err := bucket.Put(context.Background(), prefix+"g1/tracks/t_cam/c0.sfr", chunk, broadcast.ContentTypeOctets); err != nil {
		t.Fatal(err)
	}
	env := &broadcast.Env{Node: node, Usage: broadcast.NewUsage(reporter), Bucket: bucket}
	role := &recordVOD{env: env, node: node, generations: generations, cache: objectCache{limit: 1 << 20, entries: map[string][]byte{}},
		players: broadcast.NewPlayers(reporter, node, "")}
	now := time.Now().Unix()
	token, err := mc.MintToken(mc.TokenClaims{Audience: mc.DefaultTokenAudience, KeyID: "k1", Project: project, Session: recordingID,
		Role: mc.RoleSubscribe, Identity: "ada", IssuedAt: now - 1, Expires: now + 600, Nonce: "nonce-viewer-0001"}, viewers)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path, bearer string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/v1/rec/"+recordingID+"/"+path, nil)
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		role.serve(recorder, request)
		return recorder
	}
	if response := get("g1/tracks/t_cam/c0.sfr", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("without a token: %d", response.Code)
	}
	response := get("g1/tracks/t_cam/c0.sfr", token)
	if response.Code != http.StatusOK || response.Body.String() != string(chunk) ||
		response.Header().Get("Content-Type") != broadcast.ContentTypeOctets || response.Header().Get("Cache-Control") != broadcast.CacheImmutable {
		t.Fatalf("a chunk with a token: %d %q %v", response.Code, response.Body.String(), response.Header())
	}
	for _, path := range []string{"g1/tracks/t_cam/c1.sfr", "g3/recording.json", "g1/master.m3u8", "g1/../../secret"} {
		if response := get(path, token); response.Code != http.StatusNotFound {
			t.Fatalf("%s: %d, want 404", path, response.Code)
		}
	}
}
