package runcontrol

import (
	"bytes"
	"crypto/ecdh"
	"errors"
	"strings"
	"testing"
)

func TestRunGrantInterop(t *testing.T) {
	key, err := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{0x07}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if got := RunGrantPublicKey(key); got != "E75P6uryBMf9M1j8nAByGIHRdCeBKCJ+xnTzf3/pe20=" {
		t.Fatalf("public key %s", got)
	}
	attempt := RunGrantAttempt{RunID: "drun_grant_1", SeatID: "seat_train_1", AttemptID: "seat_train_1-a1"}
	token := "bhg_" + strings.Repeat("A", 43)
	const want = "V9tLNZ8jrl4Ubk4lEgVnBHIlBjSMFQwUdT0Mkz0E1CEDAwMDAwMDAwMDAwPtDeAqRCnyOHRzr4+jhUy2hQbHSMvNYloOIflI54IVqZx7yy+yT+CyovPllYvnmPbR+fGHupFa7aA/ZNzWEFo="
	random := bytes.NewReader(append(bytes.Repeat([]byte{0x09}, 32), bytes.Repeat([]byte{0x03}, 12)...))
	sealed, err := SealRunGrant(token, RunGrantPublicKey(key), attempt, random)
	if err != nil {
		t.Fatal(err)
	}
	if sealed != want {
		t.Fatalf("sealed %s", sealed)
	}
	opened, err := OpenRunGrant(want, key, attempt)
	if err != nil || opened != token {
		t.Fatalf("open: %q %v", opened, err)
	}
	other := attempt
	other.AttemptID = "seat_train_1-a2"
	if _, err := OpenRunGrant(want, key, other); !errors.Is(err, ErrRunGrantSealed) {
		t.Fatalf("another attempt opened the grant: %v", err)
	}
	stranger, err := ecdh.X25519().GenerateKey(nil)
	if err == nil {
		_, err = OpenRunGrant(want, stranger, attempt)
	}
	if !errors.Is(err, ErrRunGrantSealed) {
		t.Fatalf("another key opened the grant: %v", err)
	}
}
