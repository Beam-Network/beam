package seat

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func TestTrustedPublisherKeyRequiredOnlyWhereNeeded(t *testing.T) {
	base := func() computehost.Config {
		return computehost.Config{CacheRoot: t.TempDir(), ScratchRoot: t.TempDir(), RequirePublisherSignature: true}
	}
	unsigned := base()
	unsigned.ActionRuntimeUnsigned = true
	if _, err := NewSeatHandler(SeatConfig{Config: unsigned}); err != nil {
		t.Fatalf("a seat-only Worker accepting AR code by sha256 needs no key: %v", err)
	}
	if _, err := NewSeatHandler(SeatConfig{Config: base()}); err == nil {
		t.Fatal("a seat Worker requiring signed code started without a trusted key")
	}
	off := base()
	off.RequirePublisherSignature = false
	if _, err := NewSeatHandler(SeatConfig{Config: off}); err != nil {
		t.Fatalf("no signature policy needs no key: %v", err)
	}
}

func TestSeatSlotSignaturePolicy(t *testing.T) {
	digest := strings.Repeat("a", 64)
	unsigned := computehost.Config{CacheRoot: t.TempDir(), ScratchRoot: t.TempDir(), RequirePublisherSignature: true, ActionRuntimeUnsigned: true}
	seats, err := NewSeatHandler(SeatConfig{Config: unsigned})
	if err != nil {
		t.Fatal(err)
	}
	if err := seats.actions.VerifySlotSignature(runseat.SlotAction{ArtifactSHA256: digest}); err != nil {
		t.Fatalf("unsigned slot refused: %v", err)
	}
	if err := seats.actions.VerifySlotSignature(runseat.SlotAction{ArtifactSHA256: digest, PublisherSignature: "bad"}); err == nil {
		t.Fatal("malformed signature accepted")
	}

	publicKey, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	signed := computehost.Config{CacheRoot: t.TempDir(), ScratchRoot: t.TempDir(), RequirePublisherSignature: true,
		TrustedPublisherKeys: []string{base64.RawURLEncoding.EncodeToString(publicKey)}}
	seats, err = NewSeatHandler(SeatConfig{Config: signed})
	if err != nil {
		t.Fatal(err)
	}
	if err := seats.actions.VerifySlotSignature(runseat.SlotAction{ArtifactSHA256: digest}); err == nil {
		t.Fatal("unsigned slot accepted while signed code is required")
	}
	signature := ed25519.Sign(privateKey, []byte("beam:studio-action:v1\x00sha256:"+digest))
	if err := seats.actions.VerifySlotSignature(runseat.SlotAction{ArtifactSHA256: digest,
		PublisherSignature: base64.RawURLEncoding.EncodeToString(signature)}); err != nil {
		t.Fatalf("valid signature refused: %v", err)
	}
}
