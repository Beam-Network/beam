package runs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestActionExchangeVectors(t *testing.T) {
	for _, kind := range []string{"valid", "invalid"} {
		files, err := filepath.Glob(filepath.Join("testdata", "action-exchange", kind, "*.json"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no %s action-exchange vectors: %v", kind, err)
		}
		for _, file := range files {
			t.Run(kind+"/"+filepath.Base(file), func(t *testing.T) {
				raw, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var vector struct {
					Schema  string          `json:"schema"`
					Message string          `json:"message"`
					Payload json.RawMessage `json:"payload"`
					Expect  struct {
						Valid bool `json:"valid"`
					} `json:"expect"`
				}
				if err := json.Unmarshal(raw, &vector); err != nil || vector.Schema != "action.exchange" || vector.Message != "offer" ||
					vector.Expect.Valid != (kind == "valid") {
					t.Fatalf("vector %s does not match its directory: %v", file, err)
				}
				var offer exchangeSessionOffer
				decoder := json.NewDecoder(bytes.NewReader(vector.Payload))
				decoder.DisallowUnknownFields()
				if err = decoder.Decode(&offer); err == nil {

					err = checkExchangeOffer(offer, offer.OfferExpiresAt.Add(-time.Second))
				}
				if vector.Expect.Valid && err != nil {
					t.Fatalf("a valid offer is refused: %v", err)
				}
				if !vector.Expect.Valid && err == nil {
					t.Fatal("an invalid offer is accepted")
				}
			})
		}
	}
}
