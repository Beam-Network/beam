package broadcast

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type recSigner struct{ key ed25519.PrivateKey }

func (s recSigner) Sign(schema string, payload []byte) mc.SignedEnvelope {
	return mc.SignEnvelope(schema, payload, s.key)
}

func (s recSigner) NodeKey() string { return mc.B64URL(s.key.Public().(ed25519.PublicKey)) }

func recSignerKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestParseRecordObject(t *testing.T) {
	for rest, want := range map[string]bool{
		"g1/recording.json":           true,
		"g64/index-0.json":            true,
		"g2/timeline/t12.json":        true,
		"g1/tracks/t_cam/c0.sfr":      true,
		"g0/recording.json":           false,
		"g65/recording.json":          false,
		"g01/recording.json":          false,
		"g1/master.m3u8":              false,
		"g1/tracks/t_cam/c01.sfr":     false,
		"g1/tracks/../c0.sfr":         false,
		"g1/../g2/recording.json":     false,
		"recording.json":              false,
		"g1/tracks/t_cam/c0.sfr/more": false,
	} {
		object, ok := ParseRecordObject(rest)
		if ok != want {
			t.Errorf("%s: %v, want %v", rest, ok, want)
			continue
		}
		if ok && object.Path() != rest {
			t.Errorf("%s: path %s", rest, object.Path())
		}
	}
	chunk, _ := ParseRecordObject("g1/tracks/t_cam/c0.sfr")
	index, _ := ParseRecordObject("g1/index-0.json")
	if !chunk.Immutable() || !chunk.Media() || chunk.ContentType() != ContentTypeOctets || index.Immutable() ||
		index.CacheControl() == CacheImmutable {
		t.Fatal("chunks are immutable media, index pages are rewritten while a generation is written")
	}
}

func TestRecordAuth(t *testing.T) {
	_, viewers, _ := ed25519.GenerateKey(rand.Reader)
	_, services, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	_, nodeKey, _ := ed25519.GenerateKey(rand.Reader)
	project, session := "mprj_test", "mrec_auth0000000000000000000000"
	topology := &mc.Topology{SessionID: session, ProjectID: &project, DeliveryProfile: mc.DeliveryVOD, Epoch: 1, Revision: 1,
		ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(), Protection: mc.TopologyProtection{Mode: "e2ee"},
		View: &mc.TopologyView{NodeID: "package-1"},
		Tokens: mc.TopologyTokens{Audience: mc.DefaultTokenAudience, Keys: []mc.TokenKey{
			{KeyID: "k1", PublicKey: mc.B64URL(viewers.Public().(ed25519.PublicKey))},
			{KeyID: mc.ServiceKeyIDPrefix + "1", PublicKey: mc.B64URL(services.Public().(ed25519.PublicKey))}}},
		Nodes: []mc.TopologyNode{{NodeID: "package-1", Role: mc.RolePackage, State: "active"}, {NodeID: "edge-1", Role: mc.RoleEdge, State: "active"}},
		Links: []mc.TopologyLink{{Parent: "package-1", Child: "edge-1"}}}
	node, err := NewNode(&Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-1"},
		Details: Details{SessionID: session, NodeID: "package-1", Role: mc.RolePackage}, Topology: topology}, "worker-1", recSigner{nodeKey}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	mint := func(key ed25519.PrivateKey, keyID, identity, role, nonce string) string {
		token, err := mc.MintToken(mc.TokenClaims{Audience: mc.DefaultTokenAudience, KeyID: keyID, Project: project, Session: session,
			Role: role, Identity: identity, IssuedAt: now.Unix() - 1, Expires: now.Unix() + 600, Nonce: nonce}, key)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	request := func(token string) *http.Request {
		value := httptest.NewRequest(http.MethodGet, "/v1/rec/"+session+"/g1/recording.json", nil)
		if token != "" {
			value.Header.Set("Authorization", "Bearer "+token)
		}
		return value
	}
	var auth RecordAuth
	if _, status, _ := auth.Authorize(node, request(""), now); status != http.StatusUnauthorized {
		t.Fatalf("no token: %d", status)
	}
	if _, status, _ := auth.Authorize(node, request(mint(other, "k1", "ada", mc.RoleSubscribe, "nonce-forged-0001")), now); status != http.StatusUnauthorized {
		t.Fatalf("a token of another key: %d", status)
	}
	viewer := mint(viewers, "k1", "ada", mc.RoleSubscribe, "nonce-viewer-0001")
	access, status, _ := auth.Authorize(node, request(viewer), now)
	if status != 0 || access.Nonce != "nonce-viewer-0001" || access.Identity != "ada" || access.Token != viewer {
		t.Fatalf("a viewer's token: %d %+v", status, access)
	}
	if len(auth.tokens) != 1 {
		t.Fatalf("the verified token is cached per nonce: %d entries", len(auth.tokens))
	}

	revoked := *topology
	revoked.Revision = 2
	revoked.Tokens.Deny = mc.TokenDenyList{Nonces: []mc.TokenDenyNonce{{Nonce: "nonce-viewer-0001", Expires: now.Unix() + 600}}}
	node.Apply(&revoked)
	if _, status, code := auth.Authorize(node, request(viewer), now); status != http.StatusUnauthorized || code != mc.ErrTokenRevoked {
		t.Fatalf("a revoked token: %d %s", status, code)
	}
	child := mint(services, mc.ServiceKeyIDPrefix+"1", mc.NodeIdentityPrefix+"edge-1", mc.RoleSubscribe, "nonce-child-00001")
	if access, status, _ := auth.Authorize(node, request(child), now); status != 0 || access.Child != "edge-1" {
		t.Fatalf("a child's service token: %d %+v", status, access)
	}
	stranger := mint(services, mc.ServiceKeyIDPrefix+"1", mc.NodeIdentityPrefix+"edge-9", mc.RoleSubscribe, "nonce-stranger-001")
	if _, status, _ := auth.Authorize(node, request(stranger), now); status != http.StatusForbidden {
		t.Fatalf("a service token of a node that is no child: %d", status)
	}
}
