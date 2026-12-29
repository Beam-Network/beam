package actionrun

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

type contractVector struct {
	Contract          string          `json:"contract"`
	MessageType       string          `json:"message_type"`
	Subject           *string         `json:"subject"`
	Direction         string          `json:"direction"`
	Payload           json.RawMessage `json:"payload"`
	PayloadMsgpackHex string          `json:"payload_msgpack_hex"`
	Expect            struct {
		Valid bool            `json:"valid"`
		Error string          `json:"error"`
		Path  json.RawMessage `json:"path"`
	} `json:"expect"`
}

func TestContractVectors(t *testing.T) {
	covered := map[string]bool{}
	for _, kind := range []string{"valid", "invalid"} {
		files, err := filepath.Glob(filepath.Join("testdata", "orchestrator-action-v1", kind, "*.json"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no %s vectors: %v", kind, err)
		}
		for _, file := range files {
			name := kind + "/" + filepath.Base(file)
			t.Run(name, func(t *testing.T) {
				vector, data := readVector(t, file)
				if !orchestratorTypes[vector.MessageType] && !runtimeTypes[vector.MessageType] {
					t.Fatalf("non-orchestrator vector %s in retained producer corpus", vector.MessageType)
				}
				if !strings.HasPrefix(filepath.Base(file), vector.MessageType+"-") || vector.Expect.Valid != (kind == "valid") {
					t.Fatalf("vector %s does not match its file name or directory", name)
				}
				value, err := decodeVector(vector, data)
				if vector.Expect.Valid {
					if err != nil {
						t.Fatalf("expected valid, got %v", err)
					}
					covered[vector.MessageType] = true
					checkRoundTrip(t, vector, data, value)
					return
				}
				checkRefusal(t, vector, err)
			})
		}
	}

	for _, catalog := range []map[string]bool{orchestratorTypes, runtimeTypes} {
		for messageType := range catalog {
			if _, ok := messageSpecs[messageType]; !ok {
				t.Errorf("orchestrator message type %s has no schema", messageType)
			}
			if !covered[messageType] {
				t.Errorf("orchestrator message type %s has no valid vector", messageType)
			}
		}
	}
}

func readVector(t *testing.T, file string) (contractVector, []byte) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var vector contractVector
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	if vector.Contract != SchemaVersion {
		t.Fatalf("contract is %q", vector.Contract)
	}
	if vector.PayloadMsgpackHex != "" {
		data, err := hex.DecodeString(vector.PayloadMsgpackHex)
		if err != nil {
			t.Fatal(err)
		}
		return vector, data
	}
	tree := decodeJSONTree(t, vector.Payload)
	return vector, encodeMsgpack(nil, tree)
}

func decodeJSONTree(t *testing.T, raw []byte) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		t.Fatal(err)
	}
	converted, err := fromJSON(tree)
	if err != nil {
		t.Fatal(err)
	}
	return converted
}

func decodeVector(vector contractVector, data []byte) (any, error) {
	if vector.Subject == nil {
		return DecodeReply(vector.MessageType, data)
	}
	return Decode(*vector.Subject, data, DecodeOptions{MessageType: vector.MessageType, Direction: vector.Direction})
}

func checkRoundTrip(t *testing.T, vector contractVector, data []byte, value any) {
	t.Helper()
	encoded, err := Encode(value)
	if err != nil {
		t.Fatalf("re-encoding refused: %v", err)
	}
	if _, err := decodeVector(vector, encoded); err != nil {
		t.Fatalf("re-encoded bytes refused: %v", err)
	}
	original, _ := decodeStrictMsgpack(data)
	again, _ := decodeStrictMsgpack(encoded)
	if !reflect.DeepEqual(canonical(t, original), canonical(t, again)) {
		t.Fatalf("payload changed through the Go types:\n got %s\nwant %s", canonical(t, again), canonical(t, original))
	}
}

func canonical(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func checkRefusal(t *testing.T, vector contractVector, err error) {
	t.Helper()
	var refusal *ValidationError
	if !errors.As(err, &refusal) {
		t.Fatalf("expected %s, got %v", vector.Expect.Error, err)
	}
	var expected []string
	var single string
	if json.Unmarshal(vector.Expect.Path, &single) == nil {
		expected = []string{single}
	} else if err := json.Unmarshal(vector.Expect.Path, &expected); err != nil {
		t.Fatalf("expect.path: %v", err)
	}
	actual := map[string]bool{}
	for _, issue := range refusal.Issues {
		if issue.Code != vector.Expect.Error {
			t.Fatalf("expected only %s, got %v", vector.Expect.Error, refusal)
		}
		actual[issue.Path] = true
	}
	paths := make([]string, 0, len(actual))
	for path := range actual {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	expected = uniqueSorted(expected)
	if !reflect.DeepEqual(paths, expected) {
		t.Fatalf("expected %s at %q, got %v", vector.Expect.Error, expected, refusal)
	}
}

func uniqueSorted(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}
