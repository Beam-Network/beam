package runcontrol

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
)

func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func BodyHash(body []byte) string { return SHA256Hex(body) }

func signingText(bodyHash string) []byte { return []byte(LogSignatureDomain + "\n" + bodyHash) }

func SignBody(body []byte, key ed25519.PrivateKey) AppendItem {
	hash := BodyHash(body)
	return AppendItem{BodyBase64: base64.StdEncoding.EncodeToString(body), BodyHash: hash,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, signingText(hash)))}
}

func VerifyBody(bodyHash, signature, publicKey string) bool {
	key, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(signature)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(key), signingText(bodyHash), raw)
}

func PublicKeyBase64(key ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(key) }

func RecordHash(record Record) string {
	return SHA256Hex([]byte(LogRecordDomain + "\n" + strconv.FormatInt(record.Sequence, 10) + "\n" + record.PreviousHash + "\n" +
		record.RecordedAt + "\n" + record.BodyHash + "\n" + record.Signature))
}

type ChainError struct {
	Code  string
	Index int
}

func (err *ChainError) Error() string { return err.Code + " at record " + strconv.Itoa(err.Index) }

func VerifyChain(planHash string, records []Record, keys map[string]string) (int64, string, error) {
	previous := planHash
	for index, record := range records {
		if record.Sequence != int64(index+1) {
			return 0, "", &ChainError{Code: "sequence_gap", Index: index}
		}
		if record.PreviousHash != previous {
			return 0, "", &ChainError{Code: "chain_broken", Index: index}
		}
		body, err := base64.StdEncoding.DecodeString(record.BodyBase64)
		if err != nil || BodyHash(body) != record.BodyHash {
			return 0, "", &ChainError{Code: "body_hash_mismatch", Index: index}
		}
		if RecordHash(record) != record.RecordHash {
			return 0, "", &ChainError{Code: "record_hash_mismatch", Index: index}
		}
		var named struct {
			Author struct {
				KeyID string `json:"key_id"`
			} `json:"author"`
		}
		if err := json.Unmarshal(body, &named); err != nil {
			return 0, "", &ChainError{Code: "body_hash_mismatch", Index: index}
		}
		key, ok := keys[named.Author.KeyID]
		if !ok || !VerifyBody(record.BodyHash, record.Signature, key) {
			return 0, "", &ChainError{Code: "signature_invalid", Index: index}
		}
		previous = record.RecordHash
	}
	return int64(len(records)), previous, nil
}
