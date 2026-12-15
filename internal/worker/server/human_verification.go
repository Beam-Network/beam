package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sync"
	"time"
)

const HumanVerificationCodeLifetime = 15 * time.Minute

type HumanVerificationCode struct {
	Code      string    `json:"code"`
	CodeHash  string    `json:"code_hash"`
	ExpiresAt time.Time `json:"expires_at"`
}

func HumanVerificationCodeHash(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

type presenceCodes struct {
	mu      sync.Mutex
	now     func() time.Time
	current HumanVerificationCode
}

func (p *presenceCodes) issue() (HumanVerificationCode, error) {
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return HumanVerificationCode{}, err
	}
	code := hex.EncodeToString(secret)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current = HumanVerificationCode{
		Code: code, CodeHash: HumanVerificationCodeHash(code),
		ExpiresAt: p.now().UTC().Truncate(time.Second).Add(HumanVerificationCodeLifetime),
	}
	return p.current, nil
}

func (s *Server) humanVerificationCode(response http.ResponseWriter, _ *http.Request) {
	code, err := s.presence.issue()
	if err != nil {
		writeJSON(response, http.StatusInternalServerError, map[string]string{"error": "could not draw a human verification code"})
		return
	}
	writeJSON(response, http.StatusOK, code)
}
