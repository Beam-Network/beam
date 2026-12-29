package transfers

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func scalarRecord(t *testing.T, commitments ...string) dispatch.Record {
	t.Helper()
	payload, err := json.Marshal(contracts.MultipartTransfer{Parts: []contracts.TransferPart{{Index: 7}}})
	if err != nil {
		t.Fatal(err)
	}
	return dispatch.Record{WorkerID: "worker-1", Spec: domain.Spec{AttemptID: "offer-1", Payload: payload,
		Evidence: domain.EvidencePolicy{Commitments: commitments}}}
}

func TestTaskOfferResultReportsTheSingleDestination(t *testing.T) {
	record := scalarRecord(t, "sha256", "etag")
	result := domain.Result{State: domain.StateCompleted, Outputs: map[string]string{
		"sha256": "wrong-top-level-hash", "part.0.sha256": "wrong-part-hash",
		"part.7.sha256": "expected-hash", "part.7.etag": "expected-etag",
	}}
	payload, err := taskOfferResult(record, result)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(payload)
	if string(encoded) != `{"chunk_hash":"expected-hash","destinations":[{"etag":"expected-etag"}],"offer_id":"offer-1","worker_id":"worker-1"}` {
		t.Fatalf("unexpected task_offer_result: %s", encoded)
	}
	failed, err := taskOfferResult(record, domain.Result{State: domain.StateFailed, ErrorMessage: "destination_http_403"})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ = json.Marshal(failed)
	if string(encoded) != `{"destinations":[{"error":"destination_http_403"}],"offer_id":"offer-1","worker_id":"worker-1"}` {
		t.Fatalf("unexpected failed task_offer_result: %s", encoded)
	}
}

func TestTaskOfferResultRejectsMalformedSingleDestinationResults(t *testing.T) {
	tests := []struct {
		name   string
		parts  []contracts.TransferPart
		output map[string]string
	}{
		{name: "no parts", parts: nil, output: map[string]string{}},
		{name: "multiple parts", parts: []contracts.TransferPart{{Index: 0}, {Index: 1}}, output: map[string]string{
			"part.0.sha256": "a", "part.0.etag": "b", "part.1.sha256": "c", "part.1.etag": "d",
		}},
		{name: "missing sha256", parts: []contracts.TransferPart{{Index: 3}}, output: map[string]string{"part.3.etag": "e"}},
		{name: "missing etag", parts: []contracts.TransferPart{{Index: 3}}, output: map[string]string{"part.3.sha256": "h"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(contracts.MultipartTransfer{Parts: test.parts})
			if err != nil {
				t.Fatal(err)
			}
			_, err = taskOfferResult(dispatch.Record{Spec: domain.Spec{Payload: payload,
				Evidence: domain.EvidencePolicy{Commitments: []string{"sha256", "etag"}}}},
				domain.Result{State: domain.StateCompleted, Outputs: test.output})
			var terminal *dispatch.TerminalDeliveryError
			if !errors.As(err, &terminal) {
				t.Fatalf("expected terminal evidence error, got %v", err)
			}
		})
	}
}

func TestTaskOfferResultAlignsFanoutDestinationsWithTheOffer(t *testing.T) {
	transfer := contracts.MultipartTransfer{Fanout: true, Parts: []contracts.TransferPart{
		{Index: 0, Length: 8, ETagRequired: true}, {Index: 1, Length: 8, ETagRequired: true}, {Index: 2, Length: 8},
	}}
	payload, err := json.Marshal(transfer)
	if err != nil {
		t.Fatal(err)
	}
	record := dispatch.Record{WorkerID: "worker-1", Spec: domain.Spec{AttemptID: "offer-fanout", Payload: payload}}
	hash := strings.Repeat("a", 64)
	result := domain.Result{State: domain.StateFailed, ErrorMessage: "fanout_delivery_failed", Outputs: map[string]string{
		"part.0.state": "completed", "part.0.bytes": "8", "part.0.sha256": hash, "part.0.etag": "verified",
		"part.1.state": "failed", "part.1.error": "destination_http_403",
	}}
	built, err := taskOfferResult(record, result)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(built)
	want := `{"chunk_hash":"` + hash + `","destinations":[{"etag":"verified"},{"error":"destination_http_403"},{"error":"fanout_worker_failed"}],"offer_id":"offer-fanout","worker_id":"worker-1"}`
	if string(encoded) != want {
		t.Fatalf("unexpected fan-out result:\n got %s\nwant %s", encoded, want)
	}
	delete(result.Outputs, "part.0.etag")
	if _, err := taskOfferResult(record, result); err == nil {
		t.Fatal("missing required provider evidence was accepted")
	}
}

func TestTaskOfferResultDisposition(t *testing.T) {
	tests := []struct {
		status   string
		terminal bool
		wantErr  bool
	}{
		{status: "accepted"},
		{status: "retry", wantErr: true},
		{status: "rejected", terminal: true, wantErr: true},
		{status: "", wantErr: true},
		{status: "completed", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.status, func(t *testing.T) {
			err := taskOfferResultDisposition(taskOfferResultAcknowledgement{Status: test.status, Reason: "test"})
			if (err != nil) != test.wantErr {
				t.Fatalf("error=%v want_error=%t", err, test.wantErr)
			}
			var terminal *dispatch.TerminalDeliveryError
			if errors.As(err, &terminal) != test.terminal {
				t.Fatalf("terminal=%t want=%t error=%v", errors.As(err, &terminal), test.terminal, err)
			}
		})
	}
}
