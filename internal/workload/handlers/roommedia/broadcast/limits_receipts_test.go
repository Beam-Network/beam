package broadcast

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestReceiptLimiterFlood(t *testing.T) {
	limiter := minuteLimiter{max: 100}
	now := time.Now()
	for key := range 100 {
		for range 5 {
			limiter.allow(fmt.Sprint(key), 5, now)
		}
	}
	for flood := range 10 {
		limiter.allow(fmt.Sprintf("flood %d", flood), 5, now)
	}
	limited := 0
	for key := range 100 {
		if _, known := limiter.counts[fmt.Sprint(key)]; known && !limiter.allow(fmt.Sprint(key), 5, now) {
			limited++
		}
	}
	if limited < 90 || len(limiter.counts) > 100 {
		t.Fatalf("%d of 100 still limited, %d keys", limited, len(limiter.counts))
	}
	if !limiter.allow("0", 5, now.Add(time.Minute)) {
		t.Fatal("limited in the next minute")
	}
}

func TestReceiptBodyHoldsTheLongestPost(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	grant, err := mc.MintReceiptGrant(mc.ReceiptGrant{KeyID: "rgk-" + strings.Repeat("k", 48), Session: strings.Repeat("s", 64),
		Nonce: strings.Repeat("n", 64), Identity: strings.Repeat(`"`, 128), Role: mc.RoleSubscribe, Kind: mc.KindHuman,
		IssuedAt: mc.MaxTokenInteger - mc.TokenMaxLifetimeSeconds, Expires: mc.MaxTokenInteger, Key: mc.B64URL(key.Public().(ed25519.PublicKey))}, key)
	if err != nil {
		t.Fatal(err)
	}
	receipt := mc.ReceiptPrefix + strings.Repeat("A", mc.ReceiptMaxLength-len(mc.ReceiptPrefix)-87) + "." + strings.Repeat("A", 86)
	post := mc.HLSReceiptPost{Grant: grant, Receipt: &receipt}
	body, err := mc.MarshalWire(post)
	if err != nil || mc.ValidateHLSReceiptPost(post) != nil || len(body) > maxReceiptBody {
		t.Fatalf("a body of %d bytes: %v", len(body), err)
	}
}
