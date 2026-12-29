package runcontrol

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
)

type ModelsGrant struct {
	Header
	RunID     string `json:"run_id"`
	SeatID    string `json:"seat_id"`
	AttemptID string `json:"attempt_id"`
	PublicKey string `json:"public_key"`
}

type SealedRunGrant struct {
	Sealed    string `json:"sealed"`
	ExpiresAt string `json:"expires_at"`
}

type ModelsGrantAck struct {
	AckHeader
	SeatID *string         `json:"seat_id"`
	Grant  *SealedRunGrant `json:"grant"`
}

const (
	AckGrantRefused     = "grant_refused"
	AckGrantUnavailable = "grant_unavailable"
)

var (
	modelsGrantSchema = object(fields(orchBase("models_grant"), []field{
		req("run_id", runID), req("seat_id", runID), req("attempt_id", runID), req("public_key", publicKey),
	})...)

	sealedRunGrant = str(84, 5_544, `^[A-Za-z0-9+/]+={0,2}$`)

	modelsGrantAckSchema = refine(object(fields(ackFields("models_grant_ack", RunOrchSchemaVersion, runAckError), []field{
		req("seat_id", nullable(runID)),
		req("grant", nullable(object(req("sealed", sealedRunGrant), req("expires_at", timestamp)))),
	})...), func(c *checker, path string, value any) {
		ack := dict(value)
		ackRules(c, path, ack)
		if accepted, _ := ack["accepted"].(bool); accepted != (ack["grant"] != nil) {
			c.fail(InvalidValue, at(path, "grant"), "an accepted ack carries the sealed grant, a refused one none")
		}
	})
)

const RunGrantInfoPrefix = "beam-run-models-grant/v1"

const (
	runGrantKeyBytes   = 32
	runGrantNonceBytes = 12
	runGrantTagBytes   = 16
)

type RunGrantAttempt struct {
	RunID     string
	SeatID    string
	AttemptID string
}

func (a RunGrantAttempt) info() string {
	return RunGrantInfoPrefix + "\n" + a.RunID + "\n" + a.SeatID + "\n" + a.AttemptID
}

func runGrantAEAD(shared []byte, attempt RunGrantAttempt) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, shared, nil, attempt.info(), runGrantKeyBytes)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func SealRunGrant(token, publicKey string, attempt RunGrantAttempt, random io.Reader) (string, error) {
	if random == nil {
		random = rand.Reader
	}
	raw, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil {
		return "", err
	}
	recipient, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return "", err
	}
	seed := make([]byte, runGrantKeyBytes)
	if _, err := io.ReadFull(random, seed); err != nil {
		return "", err
	}
	ephemeral, err := ecdh.X25519().NewPrivateKey(seed)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, runGrantNonceBytes)
	if _, err := io.ReadFull(random, nonce); err != nil {
		return "", err
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return "", err
	}
	aead, err := runGrantAEAD(shared, attempt)
	if err != nil {
		return "", err
	}
	sealed := append(append(ephemeral.PublicKey().Bytes(), nonce...), aead.Seal(nil, nonce, []byte(token), nil)...)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

var ErrRunGrantSealed = errors.New("the run grant does not open for this seat attempt")

func OpenRunGrant(sealed string, key *ecdh.PrivateKey, attempt RunGrantAttempt) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < runGrantKeyBytes+runGrantNonceBytes+runGrantTagBytes+1 {
		return "", ErrRunGrantSealed
	}
	ephemeral, err := ecdh.X25519().NewPublicKey(raw[:runGrantKeyBytes])
	if err != nil {
		return "", ErrRunGrantSealed
	}
	shared, err := key.ECDH(ephemeral)
	if err != nil {
		return "", ErrRunGrantSealed
	}
	aead, err := runGrantAEAD(shared, attempt)
	if err != nil {
		return "", err
	}
	nonce := raw[runGrantKeyBytes : runGrantKeyBytes+runGrantNonceBytes]
	token, err := aead.Open(nil, nonce, raw[runGrantKeyBytes+runGrantNonceBytes:], nil)
	if err != nil {
		return "", ErrRunGrantSealed
	}
	return string(token), nil
}

func RunGrantPublicKey(key *ecdh.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())
}
