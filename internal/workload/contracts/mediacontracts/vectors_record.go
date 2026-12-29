package mediacontracts

import (
	"bytes"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
)

type recordDocVectors struct {
	Valid []struct {
		Name     string          `json:"name"`
		Document json.RawMessage `json:"document"`
	} `json:"valid"`
	Invalid []struct {
		Name       string          `json:"name"`
		Document   json.RawMessage `json:"document"`
		ExpectPath string          `json:"expect_path"`
	} `json:"invalid"`
}

func parseU64Hex(value string) uint64 {
	number, _ := strconv.ParseUint(value, 16, 64)
	return number
}

func checkRecord(dir string, report *VectorReport) error {
	var file struct {
		RecordingKey struct {
			PrivateKey     string `json:"private_key"`
			PublicKey      string `json:"public_key"`
			RecordingKeyID string `json:"recording_key_id"`
		} `json:"recording_key"`
		AAD []struct {
			Name           string `json:"name"`
			SessionID      string `json:"session_id"`
			Epoch          string `json:"epoch"`
			RecordingKeyID string `json:"recording_key_id"`
			AAD            string `json:"aad"`
		} `json:"aad"`
		Sealed []struct {
			Name       string `json:"name"`
			SessionID  string `json:"session_id"`
			Epoch      string `json:"epoch"`
			BaseKey    string `json:"base_key"`
			Ephemeral  string `json:"ephemeral"`
			Enc        string `json:"enc"`
			Ciphertext string `json:"ciphertext"`
		} `json:"sealed"`
		OpenFailures []struct {
			Name       string `json:"name"`
			SessionID  string `json:"session_id"`
			Epoch      string `json:"epoch"`
			Enc        string `json:"enc"`
			Ciphertext string `json:"ciphertext"`
		} `json:"open_failures"`
		Chunks struct {
			Valid []struct {
				Name    string `json:"name"`
				Chunk   string `json:"chunk"`
				Records []struct {
					AtUS         string `json:"at_us"`
					RTPTimestamp uint32 `json:"rtp_timestamp"`
					Layer        uint8  `json:"layer"`
					Flags        uint8  `json:"flags"`
					Frame        string `json:"frame"`
				} `json:"records"`
			} `json:"valid"`
			Invalid []struct {
				Name  string `json:"name"`
				Chunk string `json:"chunk"`
			} `json:"invalid"`
		} `json:"chunks"`
		Timeline       recordDocVectors `json:"timeline"`
		Index          recordDocVectors `json:"index"`
		IndexEnvelopes []struct {
			Name        string         `json:"name"`
			Envelope    SignedEnvelope `json:"envelope"`
			RecordingID string         `json:"recording_id"`
			SessionID   string         `json:"session_id"`
			NodeID      string         `json:"node_id"`
			PublicKey   string         `json:"public_key"`
			Generation  int64          `json:"generation"`
			Expect      string         `json:"expect"`
		} `json:"index_envelopes"`
		ObjectChecks []struct {
			Name   string `json:"name"`
			URI    string `json:"uri"`
			Body   string `json:"body"`
			Expect bool   `json:"expect"`
		} `json:"object_checks"`
		RecordingFile recordDocVectors `json:"recording_file"`
	}
	if err := load(dir, "beam-media-record-v1.json", &file); err != nil {
		return err
	}

	report.count("record")
	private := hexBytes(file.RecordingKey.PrivateKey)
	key, err := ecdh.X25519().NewPrivateKey(private)
	if err != nil {
		return err
	}
	public, err := DecodeB64URL(file.RecordingKey.PublicKey)
	if err != nil || !bytes.Equal(key.PublicKey().Bytes(), public) {
		report.fail("record recording_key: public key does not match the private key")
	}
	keyID := file.RecordingKey.RecordingKeyID
	if got := RecordingKeyID(public); got != keyID {
		report.fail("record recording_key: id %s, want %s", got, keyID)
	}
	for _, vector := range file.AAD {
		report.count("record")
		aad, err := RecordingKeyAAD(vector.SessionID, parseU64Hex(vector.Epoch), vector.RecordingKeyID)
		if err != nil || hex.EncodeToString(aad) != vector.AAD {
			report.fail("record aad/%s: %x (%v)", vector.Name, aad, err)
		}
	}
	for _, vector := range file.Sealed {
		report.count("record")
		epoch := parseU64Hex(vector.Epoch)
		baseKey := hexBytes(vector.BaseKey)
		enc, ciphertext, err := SealRecordingKeyDeterministic(hexBytes(vector.Ephemeral), public, vector.SessionID, epoch, baseKey)
		if err != nil || B64URL(enc) != vector.Enc || B64URL(ciphertext) != vector.Ciphertext {
			report.fail("record sealed/%s: sealing differs (%v)", vector.Name, err)
		}
		opened, err := OpenRecordingKey(private, vector.SessionID, epoch, keyID, mustB64(vector.Enc), mustB64(vector.Ciphertext))
		if err != nil || !bytes.Equal(opened, baseKey) {
			report.fail("record sealed/%s: does not open to base_key (%v)", vector.Name, err)
		}
		if err := ValidateRecordingKeyPost(RecordingKeyPost{SessionID: vector.SessionID, Epoch: int64(epoch), RecordingKeyID: keyID,
			Enc: vector.Enc, Ciphertext: vector.Ciphertext}); err != nil {
			report.fail("record sealed/%s: the post body is refused: %v", vector.Name, err)
		}
	}
	for _, vector := range file.OpenFailures {
		report.count("record")
		if _, err := OpenRecordingKey(private, vector.SessionID, parseU64Hex(vector.Epoch), keyID, mustB64(vector.Enc),
			mustB64(vector.Ciphertext)); err == nil {
			report.fail("record open_failures/%s: opens", vector.Name)
		}
	}

	for _, vector := range file.Chunks.Valid {
		report.count("record")
		data := hexBytes(vector.Chunk)
		records, err := ParseSFrameChunk(data)
		if err != nil || len(records) != len(vector.Records) {
			report.fail("record chunks valid/%s: %d records (%v), want %d", vector.Name, len(records), err, len(vector.Records))
			continue
		}
		expected := make([]SFrameChunkRecord, len(vector.Records))
		for index, want := range vector.Records {
			expected[index] = SFrameChunkRecord{AtUS: parseU64Hex(want.AtUS), RTPTimestamp: want.RTPTimestamp, Layer: want.Layer,
				Flags: want.Flags, Frame: hexBytes(want.Frame)}
			got := records[index]
			if got.AtUS != expected[index].AtUS || got.RTPTimestamp != want.RTPTimestamp || got.Layer != want.Layer ||
				got.Flags != want.Flags || !bytes.Equal(got.Frame, expected[index].Frame) {
				report.fail("record chunks valid/%s: record %d differs", vector.Name, index)
			}
		}
		if !bytes.Equal(EncodeSFrameChunk(expected), data) {
			report.fail("record chunks valid/%s: encoding differs", vector.Name)
		}
	}
	for _, vector := range file.Chunks.Invalid {
		report.count("record")
		if _, err := ParseSFrameChunk(hexBytes(vector.Chunk)); !errors.Is(err, ErrSFrameChunk) {
			report.fail("record chunks invalid/%s: got %v, want ErrSFrameChunk", vector.Name, err)
		}
	}

	for _, group := range []struct {
		name     string
		vectors  recordDocVectors
		validate func([]byte) error
	}{
		{"timeline", file.Timeline, func(data []byte) error { _, err := ValidateRecordTimelinePageJSON(data); return err }},
		{"index", file.Index, func(data []byte) error { _, err := ValidateRecordIndexPageJSON(data); return err }},
		{"recording_file", file.RecordingFile, func(data []byte) error { _, err := ValidateSFrameRecordingFileJSON(data); return err }},
	} {
		for _, vector := range group.vectors.Valid {
			report.count("record")
			if err := group.validate(vector.Document); err != nil {
				report.fail("record %s valid/%s: %v", group.name, vector.Name, err)
			}
		}
		for _, vector := range group.vectors.Invalid {
			report.count("record")
			var issue *RecordIssue
			if err := group.validate(vector.Document); !errors.As(err, &issue) || issue.Path != vector.ExpectPath {
				report.fail("record %s invalid/%s: got %v, want an issue at %q", group.name, vector.Name, err, vector.ExpectPath)
			}
		}
	}

	var verified *RecordIndexPage
	codes := map[error]string{nil: "ok", ErrRecordIndexEnvelope: "envelope_invalid", ErrRecordIndexMismatch: "index_mismatch"}
	for _, vector := range file.IndexEnvelopes {
		report.count("record")
		publicKey, _ := DecodeB64URL(vector.PublicKey)
		page, err := OpenRecordIndexPage(vector.Envelope, RecordIndexExpectation{RecordingID: vector.RecordingID,
			SessionID: vector.SessionID, NodeID: vector.NodeID, PublicKey: publicKey, Generation: vector.Generation})
		if got, known := codes[err]; !known || got != vector.Expect {
			report.fail("record index_envelopes/%s: got %v, want %s", vector.Name, err, vector.Expect)
		}
		if err == nil && verified == nil {
			verified = page
		}
	}
	if verified == nil {
		report.fail("record object_checks: no index envelope opens")
		return nil
	}
	for _, vector := range file.ObjectChecks {
		report.count("record")
		if got := CheckRecordObject(*verified, vector.URI, hexBytes(vector.Body)); got != vector.Expect {
			report.fail("record object_checks/%s: got %v, want %v", vector.Name, got, vector.Expect)
		}
	}
	return nil
}

func mustB64(value string) []byte {
	decoded, _ := DecodeB64URL(value)
	return decoded
}
