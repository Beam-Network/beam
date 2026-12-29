package runcontrol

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

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

type contractVector struct {
	Contract          string          `json:"contract"`
	Description       string          `json:"description"`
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

var vectorContracts = map[string]string{
	"run-orch-v1":        RunOrchSchemaVersion,
	"member-host-v1":     MemberHostSchemaVersion,
	"member-run-v3":      MemberRunProtocol,
	"run-log-v1":         RunLogSchemaVersion,
	"distributed-run-v1": DistributedRunSchemaVersion,
}

func messageTypesInScope() map[string][]string {
	types := map[string][]string{}
	for messageType := range runOrchSpecs {
		types[RunOrchSchemaVersion] = append(types[RunOrchSchemaVersion], messageType)
	}
	for messageType := range memberHostSpecs {
		types[MemberHostSchemaVersion] = append(types[MemberHostSchemaVersion], messageType)
	}
	for messageType := range hostFrameTypes {
		types[MemberRunProtocol] = append(types[MemberRunProtocol], messageType)
	}
	for messageType := range programFrameTypes {
		types[MemberRunProtocol] = append(types[MemberRunProtocol], messageType)
	}
	for kind := range entryKinds {
		types[RunLogSchemaVersion] = append(types[RunLogSchemaVersion], kind)
	}
	types[RunLogSchemaVersion] = append(types[RunLogSchemaVersion], "record")
	for messageType := range documentSpecs {
		types[DistributedRunSchemaVersion] = append(types[DistributedRunSchemaVersion], messageType)
	}
	return types
}

func TestContractVectors(t *testing.T) {
	covered := map[string]map[string]bool{}
	for directory, contract := range vectorContracts {
		covered[contract] = map[string]bool{}
		for _, kind := range []string{"valid", "invalid"} {
			files, err := filepath.Glob(filepath.Join("testdata", directory, kind, "*.json"))
			if err != nil || len(files) == 0 {
				t.Fatalf("no %s/%s vectors: %v", directory, kind, err)
			}
			for _, file := range files {
				name := directory + "/" + kind + "/" + filepath.Base(file)
				t.Run(name, func(t *testing.T) {
					vector := readVector(t, file)
					if vector.Contract != contract || !strings.HasPrefix(filepath.Base(file), vector.MessageType+"-") ||
						vector.Expect.Valid != (kind == "valid") {
						t.Fatalf("vector %s does not match its directory or file name", name)
					}
					value, err := runVector(t, vector)
					if !vector.Expect.Valid {
						checkRefusal(t, vector, err)
						return
					}
					if err != nil {
						t.Fatalf("expected valid, got %v", err)
					}
					covered[contract][vector.MessageType] = true
					checkRoundTrip(t, vector, value)
				})
			}
		}
	}
	for contract, types := range messageTypesInScope() {
		for _, messageType := range types {
			if !covered[contract][messageType] {
				t.Errorf("%s message type %s has no valid vector", contract, messageType)
			}
		}
	}
}

func readVector(t *testing.T, file string) contractVector {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var vector contractVector
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatal(err)
	}
	return vector
}

func msgpackVector(vector contractVector) bool {
	return vector.Contract == RunOrchSchemaVersion || (vector.Contract == MemberHostSchemaVersion && vector.Subject != nil)
}

func vectorBytes(t *testing.T, vector contractVector) []byte {
	t.Helper()
	if vector.PayloadMsgpackHex != "" {
		data, err := hex.DecodeString(vector.PayloadMsgpackHex)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if msgpackVector(vector) {
		return actionrun.EncodeMsgpack(jsonTree(t, vector.Payload))
	}
	return vector.Payload
}

func jsonTree(t *testing.T, raw []byte) any {
	t.Helper()
	tree, err := parseJSON(raw)
	if err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	return tree
}

func runVector(t *testing.T, vector contractVector) (any, error) {
	t.Helper()
	data := vectorBytes(t, vector)
	if msgpackVector(vector) {
		subject := ""
		if vector.Subject != nil {
			subject = *vector.Subject
		}
		return Decode(subject, data, DecodeOptions{MessageType: vector.MessageType, Direction: vector.Direction})
	}
	return ValidateJSON(vector.Contract, vector.MessageType, vector.Direction, data)
}

func checkRoundTrip(t *testing.T, vector contractVector, value any) {
	t.Helper()
	var original, again any
	switch {
	case msgpackVector(vector):
		data := vectorBytes(t, vector)
		original, _ = actionrun.DecodeStrictMsgpack(data)
		encoded, err := Encode(value)
		if err != nil {
			t.Fatalf("re-encoding refused: %v", err)
		}
		if _, err := Decode(*vector.Subject, encoded, DecodeOptions{MessageType: vector.MessageType}); err != nil {
			t.Fatalf("re-encoded bytes refused: %v", err)
		}
		again, _ = actionrun.DecodeStrictMsgpack(encoded)
	case vector.Contract == MemberHostSchemaVersion && slicesContains(agentSeatTypes, vector.MessageType):

		if _, err := Encode(value); err == nil {
			t.Fatalf("%s encoded for the orchestrator plane", vector.MessageType)
		}
		if _, ok := ParseSubject(BuildSubject("testnet", "runtime", "HotKey", vector.MessageType)); ok {
			t.Fatalf("%s parsed as a runtime plane subject", vector.MessageType)
		}
		if _, ok := ParseSubject(BuildSubject("testnet", "orch", "HotKey", vector.MessageType)); ok {
			t.Fatalf("%s parsed as an orch plane subject", vector.MessageType)
		}
		original = jsonTree(t, vector.Payload)
		again = jsonRoundTrip(t, vector, value)
	case vector.Contract == MemberHostSchemaVersion:

		original = jsonTree(t, vector.Payload)
		direction := "orch"
		if slicesContains(engineToHostTypes, vector.MessageType) {
			direction = "runtime"
		}
		encoded, err := Encode(value)
		if err != nil {
			t.Fatalf("re-encoding refused: %v", err)
		}
		decoded, err := Decode(BuildSubject("testnet", direction, "HotKey", vector.MessageType), encoded, DecodeOptions{})
		if err != nil {
			t.Fatalf("re-encoded bytes refused: %v", err)
		}
		again = jsonRoundTrip(t, vector, decoded)
	case vector.Contract == MemberRunProtocol:
		original = jsonTree(t, vector.Payload)
		decode := DecodeHostFrame
		if vector.Direction == "program" {
			decode = DecodeProgramFrame
		}
		if _, err := decode(vector.Payload); err != nil {
			t.Fatalf("frame decoder refused: %v", err)
		}
		encoded, err := EncodeFrame(value)
		if err != nil {
			t.Fatalf("re-encoding refused: %v", err)
		}
		if _, err := decode(encoded); err != nil {
			t.Fatalf("re-encoded frame refused: %v", err)
		}
		again = jsonTree(t, encoded)
	case vector.Contract == RunLogSchemaVersion && vector.MessageType != "record":
		original = jsonTree(t, vector.Payload)
		entry, err := DecodeEntry(vector.Payload)
		if err != nil {
			t.Fatalf("entry decoder refused: %v", err)
		}
		encoded, err := EncodeEntry(*entry)
		if err != nil {
			t.Fatalf("re-encoding refused: %v", err)
		}
		if _, err := DecodeEntry(encoded); err != nil {
			t.Fatalf("re-encoded entry refused: %v", err)
		}
		again = jsonTree(t, encoded)
	default:
		original = jsonTree(t, vector.Payload)
		again = jsonRoundTrip(t, vector, value)
	}
	if canonical(t, original) != canonical(t, again) {
		t.Fatalf("payload changed through the Go types:\n got %s\nwant %s", canonical(t, again), canonical(t, original))
	}
}

func jsonRoundTrip(t *testing.T, vector contractVector, value any) any {
	t.Helper()
	encoded, err := marshalJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateJSON(vector.Contract, vector.MessageType, vector.Direction, encoded); err != nil {
		t.Fatalf("re-encoded JSON refused: %v", err)
	}
	return jsonTree(t, encoded)
}

func slicesContains(values []string, value string) bool {
	for _, entry := range values {
		if entry == value {
			return true
		}
	}
	return false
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
	actual := []string{}
	for _, issue := range refusal.Issues {
		if issue.Code != vector.Expect.Error {
			t.Fatalf("expected only %s, got %v", vector.Expect.Error, refusal)
		}
		actual = append(actual, issue.Path)
	}
	if !reflect.DeepEqual(uniqueSorted(actual), uniqueSorted(expected)) {
		t.Fatalf("expected %s at %q, got %v", vector.Expect.Error, uniqueSorted(expected), refusal)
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

type chainVector struct {
	Contract string            `json:"contract"`
	PlanHash string            `json:"plan_hash"`
	RunID    string            `json:"run_id"`
	Keys     map[string]string `json:"keys"`
	Records  []json.RawMessage `json:"records"`
	Expect   struct {
		Valid bool `json:"valid"`
		Head  struct {
			Sequence int64  `json:"sequence"`
			Hash     string `json:"hash"`
		} `json:"head"`
		Error string `json:"error"`
		Index int    `json:"index"`
	} `json:"expect"`
}

func TestChainVectors(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "run-log-v1", "chain", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no chain vectors: %v", err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var vector chainVector
			if err := json.Unmarshal(raw, &vector); err != nil {
				t.Fatal(err)
			}
			if vector.Contract != RunLogSchemaVersion {
				t.Fatalf("contract is %q", vector.Contract)
			}
			records := make([]Record, 0, len(vector.Records))
			for index, rawRecord := range vector.Records {
				value, err := ValidateJSON(RunLogSchemaVersion, "record", "", rawRecord)
				if err != nil {
					t.Fatalf("record %d: %v", index, err)
				}
				record := *value.(*Record)
				body, err := decodeBase64(record.BodyBase64)
				if err != nil {
					t.Fatalf("record %d body: %v", index, err)
				}
				entry, err := DecodeEntry(body)
				if err != nil {
					t.Fatalf("record %d body is not a valid entry: %v", index, err)
				}
				if entry.PlanHash != vector.PlanHash || entry.RunID != vector.RunID {
					t.Fatalf("record %d belongs to another run", index)
				}
				records = append(records, record)
			}
			sequence, head, err := VerifyChain(vector.PlanHash, records, vector.Keys)
			if vector.Expect.Valid {
				if err != nil {
					t.Fatalf("expected a valid chain, got %v", err)
				}
				if sequence != vector.Expect.Head.Sequence || head != vector.Expect.Head.Hash {
					t.Fatalf("head is %d %s, want %d %s", sequence, head, vector.Expect.Head.Sequence, vector.Expect.Head.Hash)
				}
				return
			}
			var chainErr *ChainError
			if !errors.As(err, &chainErr) {
				t.Fatalf("expected %s at %d, got %v", vector.Expect.Error, vector.Expect.Index, err)
			}
			if chainErr.Code != vector.Expect.Error || chainErr.Index != vector.Expect.Index {
				t.Fatalf("expected %s at %d, got %s at %d", vector.Expect.Error, vector.Expect.Index, chainErr.Code, chainErr.Index)
			}
		})
	}
}

func decodeBase64(text string) ([]byte, error) {
	var out []byte
	err := json.NewDecoder(bytes.NewReader([]byte(`"` + text + `"`))).Decode(&out)
	return out, err
}
