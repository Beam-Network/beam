package rooms

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestRoomWorkloadProgressAndResultUseCanonicalFlatWire(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	identity := contracts.RoomWorkloadIdentity{WorkloadID: "work-1", Kind: domain.KindRoomStream,
		UnitID: "unit-1", Epoch: 2, Attempt: 3, WorkerID: "worker-1"}
	progressDetails, _ := json.Marshal(contracts.StreamProgressDetails{Sequence: 7, Bytes: 1024, BufferedBytes: 4, Dropped: 1})
	progress, err := encodeRoomWorkloadProgress(contracts.RoomGenericProgress{Identity: identity, Details: progressDetails, At: now})
	if err != nil {
		t.Fatal(err)
	}
	assertCanonicalRoomWireKeys(t, progress, []string{"type", "schema_version", "kind", "workload_id", "unit_id",
		"epoch", "attempt", "worker_id", "progress_id", "reported_at", "details"})

	resultDetails, _ := json.Marshal(contracts.StreamResultDetails{Sequence: 8, Bytes: 2048, TerminalReason: "ended"})
	result, err := encodeRoomWorkloadResult(contracts.RoomGenericResult{Identity: identity, State: contracts.RoomCompleted,
		Details: resultDetails, Failures: []contracts.RoomWorkloadFailure{}}, now)
	if err != nil {
		t.Fatal(err)
	}
	assertCanonicalRoomWireKeys(t, result, []string{"type", "schema_version", "kind", "workload_id", "unit_id",
		"epoch", "attempt", "worker_id", "result_id", "reported_at", "details", "failures"})
	var resultObject map[string]json.RawMessage
	_ = json.Unmarshal(result, &resultObject)
	if string(resultObject["failures"]) != "[]" {
		t.Fatalf("canonical failures must be an array, got %s", resultObject["failures"])
	}
}

func assertCanonicalRoomWireKeys(t *testing.T, encoded []byte, wanted []string) {
	t.Helper()
	var value map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	if len(value) != len(wanted) {
		t.Fatalf("wire keys=%v want=%v payload=%s", mapKeys(value), wanted, encoded)
	}
	for _, key := range wanted {
		if _, ok := value[key]; !ok {
			t.Fatalf("canonical key %q missing from %s", key, encoded)
		}
	}
	for _, forbidden := range []string{"identity", "definition", "worker_spec", "source", "targets"} {
		if _, leaked := value[forbidden]; leaked {
			t.Fatalf("private key %q leaked into %s", forbidden, encoded)
		}
	}
}

func mapKeys(value map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	return keys
}
