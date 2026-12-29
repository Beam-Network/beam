package sfu

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

type admissionFixture struct {
	session  *Session
	seal     *ecdh.PrivateKey
	grants   ed25519.PrivateKey
	receipts bool
}

func newAdmissionFixture(t *testing.T) *admissionFixture {
	t.Helper()
	f := &admissionFixture{receipts: true}
	f.seal, _ = ecdh.X25519().GenerateKey(rand.Reader)
	_, f.grants, _ = ed25519.GenerateKey(rand.Reader)
	key, _ := usage.NewKey()
	reporter, err := usage.New(usage.Config{WorkloadID: "wl-1", SessionID: "msn_test", NodeID: "sfu-1", WorkerID: "worker-1", Role: mediacontracts.RoleSFU,
		Features: func() (bool, bool) { return true, f.receipts }}, key)
	if err != nil {
		t.Fatal(err)
	}
	f.session = &Session{opts: Options{Usage: reporter}, view: &mediacontracts.Topology{Usage: &mediacontracts.UsageSettings{
		SealKeys:  []mediacontracts.UsageSealKey{{KeyID: "usk-1", PublicKey: mediacontracts.B64URL(f.seal.PublicKey().Bytes())}},
		GrantKeys: []mediacontracts.ReceiptGrantKey{{KeyID: "rgk-1", PublicKey: mediacontracts.B64URL(f.grants.Public().(ed25519.PublicKey))}}}}}
	return f
}

func (f *admissionFixture) grant(t *testing.T, claims mediacontracts.TokenClaims) string {
	t.Helper()
	value, err := mediacontracts.MintReceiptGrant(mediacontracts.ReceiptGrantFor(claims, "rgk-1", mediacontracts.B64URL(make([]byte, 32))), f.grants)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestAdmissionProof(t *testing.T) {
	f := newAdmissionFixture(t)
	now := time.Now()
	claims := mediacontracts.TokenClaims{Session: "msn_test", Nonce: "nonce-00000000001", Identity: "user-1", Role: mediacontracts.RolePublish,
		IssuedAt: now.Unix(), Expires: now.Unix() + 600}
	request := func(grants ...string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/rtc/msn_test/whip", nil)
		r.Header.Set("Authorization", "Bearer bmt1.payload.signature")
		query := r.URL.Query()
		for _, grant := range grants {
			query.Add("receipt_grant", grant)
		}
		r.URL.RawQuery = query.Encode()
		return r
	}
	own := f.grant(t, claims)
	sealed := func(name string, got admission) {
		t.Helper()
		if got.grant != nil || got.proof == nil || got.proof.Type != mediacontracts.ProofSealedToken || got.proof.VerifiedMS != now.UnixMilli() {
			t.Fatalf("%s: %+v", name, got.proof)
		}
		token, err := mediacontracts.OpenSealedToken(*got.proof, f.seal.Bytes(), mediacontracts.ProofBinding{SessionID: "msn_test", NodeID: "sfu-1",
			WorkloadID: "wl-1", ConnectionID: got.id, TokenNonce: claims.Nonce})
		if err != nil || token != "bmt1.payload.signature" {
			t.Fatalf("%s: %q %v", name, token, err)
		}
	}
	sealed("no grant", f.session.admitted(request(), claims, now.UnixMilli()))
	sealed("two grants", f.session.admitted(request(own, own), claims, now.UnixMilli()))
	other := claims
	other.Nonce = "nonce-00000000002"
	sealed("another token's grant", f.session.admitted(request(f.grant(t, other)), claims, now.UnixMilli()))
	lower := claims
	lower.Role = mediacontracts.RoleSubscribe
	sealed("a grant of another role", f.session.admitted(request(f.grant(t, lower)), claims, now.UnixMilli()))
	if got := f.session.admitted(request(own), claims, now.UnixMilli()); got.grant == nil || got.proof.Type != mediacontracts.ProofGrant || *got.proof.Grant != own {
		t.Fatalf("%+v", got.proof)
	}
	f.receipts = false
	sealed("receipts off", f.session.admitted(request(own), claims, now.UnixMilli()))

	child := claims
	child.Identity = mediacontracts.NodeIdentityPrefix + "relay-1"
	if got := f.session.admitted(request(), child, now.UnixMilli()); got.proof != nil {
		t.Fatal("a child's proof")
	}
	f.session.view.Usage = nil
	if got := f.session.admitted(request(own), claims, now.UnixMilli()); got.proof != nil || !mediacontracts.UsageConnectionIDPattern.MatchString(got.id) {
		t.Fatalf("%+v", got)
	}
}
