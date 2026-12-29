//go:build go1.26

package mediacontracts

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"testing"
)

func TestHPKEMatchesStandardLibrary(t *testing.T) {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	info, aad, plaintext := []byte("info"), []byte("aad"), []byte("bmt1.payload.signature")
	stdPublic, err := hpke.NewDHKEMPublicKey(private.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	stdPrivate, err := hpke.NewDHKEMPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := HPKESeal(private.PublicKey().Bytes(), info, aad, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := hpke.NewRecipient(sealed[:HPKEEncBytes], stdPrivate, hpke.HKDFSHA256(), hpke.AES128GCM(), info)
	if err != nil {
		t.Fatal(err)
	}
	if opened, err := recipient.Open(aad, sealed[HPKEEncBytes:]); err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("crypto/hpke does not open HPKESeal: %v", err)
	}
	enc, sender, err := hpke.NewSender(stdPublic, hpke.HKDFSHA256(), hpke.AES128GCM(), info)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := sender.Seal(aad, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if opened, err := HPKEOpen(private.Bytes(), info, aad, append(enc, ciphertext...)); err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("HPKEOpen does not open crypto/hpke: %v", err)
	}
	if _, err := HPKEOpen(private.Bytes(), info, []byte("other"), sealed); err == nil {
		t.Fatal("opened with other associated data")
	}
}
