package broadcast

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func topologyVector(t *testing.T, n int, viewOf string) *mc.Topology {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "mediacontracts", "testdata", "vectors", "media-topology-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Valid []struct {
			Topology map[string]any `json:"topology"`
		} `json:"valid"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	raw := vectors.Valid[n].Topology
	if viewOf != "" {
		raw["view"] = map[string]any{"node_id": viewOf}
	}
	encoded, _ := json.Marshal(raw)
	topology, err := mc.ValidateTopologyJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return topology
}

func serviceToken(t *testing.T, session, node string) *string {
	t.Helper()
	token, err := mc.MintToken(mc.TokenClaims{Audience: mc.DefaultTokenAudience, KeyID: mc.ServiceKeyIDPrefix + "1", Project: "mprj_test0000000000000000000000", Session: session,
		Role: mc.RoleSubscribe, Identity: mc.NodeIdentityPrefix + node, IssuedAt: 1798761600, Expires: 1798765200,
		Nonce: "nonce-service-0001"}, recSignerKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return &token
}

func TestRecordNodeDetails(t *testing.T) {
	view := topologyVector(t, 16, "")
	session := view.SessionID
	recordingID := "mrec_details0000000000000000000"
	generation := int64(1)
	details := Details{SessionID: session, Profile: mc.ProfileRecordSFrameV1, NodeID: "record-1", Role: mc.RoleRecord,
		ServiceToken: serviceToken(t, session, "record-1"),
		Recording: &mc.NodeRecording{RecordingID: recordingID, BucketPrefix: "media/mprj_test/" + session + "/" + recordingID + "/",
			Generation: &generation}}
	if err := checkDetails(details, view); err != nil {
		t.Fatalf("a record node's details: %v", err)
	}
	without := details
	without.Recording = nil
	if err := checkDetails(without, view); err == nil || !strings.Contains(err.Error(), "record node") {
		t.Fatalf("a record node without its recording: %v", err)
	}
	secret := strings.Repeat("ab", 32)
	withSecret := details
	withSecret.PlaybackSecret = &secret
	if err := checkDetails(withSecret, view); err == nil {
		t.Fatal("a record node with a playback secret was admitted")
	}

	vod := topologyVector(t, 17, "")
	var packageNode string
	for _, node := range vod.Nodes {
		if node.Role == mc.RolePackage {
			packageNode = node.NodeID
		}
	}
	vod = topologyVector(t, 17, packageNode)
	if !ServesRecording(vod) || vod.Ladder != nil || vod.Packaging != nil {
		t.Fatal("vector 17 is the vod topology of an SFrame recording")
	}
	generations := int64(2)
	vodDetails := Details{SessionID: vod.SessionID, Profile: mc.ProfilePackageLLHLSV1, NodeID: packageNode, Role: mc.RolePackage,
		PlaybackSecret: &secret, Recording: &mc.NodeRecording{RecordingID: vod.SessionID,
			BucketPrefix: "media/mprj_test/msn_live/" + vod.SessionID + "/", Generations: &generations}}
	if err := checkDetails(vodDetails, vod); err != nil {
		t.Fatalf("the package of an SFrame recording's vod topology: %v", err)
	}
}
