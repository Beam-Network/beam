package evidence

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

func TestCanonicalTransferReceiptIsDeterministicAndDetectsTampering(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey), InstanceID: "instance-1"}
	completedAt := time.Date(2026, 8, 14, 12, 30, 0, 123, time.UTC)
	spec := domain.Spec{
		WorkloadID: "work-1", AttemptID: "attempt-1", Identity: identity,
		Kind: domain.KindTransferMultipart, Evidence: domain.EvidencePolicy{ReceiptRequired: true, Commitments: []string{"sha256", "etag"}},
	}
	result := domain.Result{
		WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, State: domain.StateCompleted, BytesProcessed: 42,
		Outputs:   map[string]string{"part.0.etag": "etag-1", "part.0.sha256": "digest-1", "private_url": "must-not-leak"},
		StartedAt: completedAt.Add(-time.Second), CompletedAt: completedAt,
	}
	first, err := NewWorkloadReceipt(identity, privateKey, spec, result)
	if err != nil {
		t.Fatal(err)
	}
	result.Outputs = map[string]string{"private_url": "must-not-leak", "part.0.sha256": "digest-1", "part.0.etag": "etag-1"}
	second, err := NewWorkloadReceipt(identity, privateKey, spec, result)
	if err != nil {
		t.Fatal(err)
	}
	if first.ReceiptID != second.ReceiptID || first.Signature != second.Signature {
		t.Fatalf("canonical receipt changed across map order: %s != %s", first.ReceiptID, second.ReceiptID)
	}
	if first.Type != ReceiptTransfer || len(first.Commitments) != 3 {
		t.Fatalf("unexpected receipt: %+v", first)
	}
	for _, commitment := range first.Commitments {
		if commitment.Name == "private_url" {
			t.Fatal("private output leaked into receipt commitments")
		}
	}
	tampered := first
	tampered.BytesProcessed++
	if tampered.Verify() == nil {
		t.Fatal("tampered receipt passed signature verification")
	}
}

func TestTransferReceiptCommitsAuthenticatedPartEvidence(t *testing.T) {
	_, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	publicKey := privateKey.Public().(ed25519.PublicKey)
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey)}
	now := time.Now().UTC()
	receipt, err := NewWorkloadReceipt(identity, privateKey, domain.Spec{
		WorkloadID: "offer-box", AttemptID: "offer-box", Identity: identity, Kind: domain.KindTransferMultipart,
		Evidence: domain.EvidencePolicy{ReceiptRequired: true,
			Commitments: []string{"sha256", "sha1", "request_count", "provider_part_id"}},
	}, domain.Result{State: domain.StateCompleted, StartedAt: now.Add(-time.Second), CompletedAt: now, Outputs: map[string]string{
		"part.0.sha256": "digest-256", "part.0.sha1": "digest-1", "part.0.request_count": "2",
		"part.0.provider_part_id": "PART8", "part.0.unlisted": "ignored",
	}})
	if err != nil {
		t.Fatal(err)
	}
	committed := map[string]string{}
	for _, commitment := range receipt.Commitments {
		committed[commitment.Name] = commitment.Value
	}
	if committed["part.0.sha1"] != "digest-1" || committed["part.0.request_count"] != "2" ||
		committed["part.0.provider_part_id"] != "PART8" || committed["part.0.sha256"] != "digest-256" ||
		committed["part.0.unlisted"] != "" || receipt.Verify() != nil {
		t.Fatalf("authenticated evidence is not committed: %+v", receipt.Commitments)
	}
}

func TestTransferReceiptCommitsSourceDigestEvidence(t *testing.T) {
	_, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	publicKey := privateKey.Public().(ed25519.PublicKey)
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey)}
	now := time.Now().UTC()
	receipt, err := NewWorkloadReceipt(identity, privateKey, domain.Spec{
		WorkloadID: "offer-digest", AttemptID: "offer-digest", Identity: identity, Kind: domain.KindTransferSourceDigest,
		Evidence: domain.EvidencePolicy{ReceiptRequired: true, Commitments: []string{"sha1", "sha256", "bytes"}},
	}, domain.Result{State: domain.StateCompleted, StartedAt: now.Add(-time.Second), CompletedAt: now, BytesProcessed: 4096,
		Outputs: map[string]string{"sha1": "digest-1", "sha256": "digest-256", "bytes": "4096"}})
	if err != nil {
		t.Fatal(err)
	}
	committed := map[string]string{}
	for _, commitment := range receipt.Commitments {
		committed[commitment.Name] = commitment.Value
	}
	if receipt.Type != ReceiptTransfer || committed["sha1"] != "digest-1" || committed["sha256"] != "digest-256" ||
		committed["bytes"] != "4096" || receipt.Verify() != nil {
		t.Fatalf("source digest evidence is not committed: %s %+v", receipt.Type, receipt.Commitments)
	}
}

func TestFileJournalPersistsPendingAndAcknowledgedReceipts(t *testing.T) {
	_, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	publicKey := privateKey.Public().(ed25519.PublicKey)
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey)}
	now := time.Now().UTC()
	receipt, err := NewWorkloadReceipt(identity, privateKey, domain.Spec{
		WorkloadID: "work", AttemptID: "attempt", Identity: identity, Kind: domain.KindRoomMedia,
	}, domain.Result{State: domain.StateCompleted, StartedAt: now.Add(-time.Second), CompletedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "receipts", "journal.json")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if inserted, err := journal.Put(receipt); err != nil || !inserted {
		t.Fatalf("inserted=%v err=%v", inserted, err)
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if pending := reopened.Pending(); len(pending) != 1 || pending[0].ReceiptID != receipt.ReceiptID {
		t.Fatalf("pending=%+v", pending)
	}
	acknowledgedAt := now.Add(time.Second)
	if err := reopened.Acknowledge(receipt.ReceiptID, acknowledgedAt); err != nil {
		t.Fatal(err)
	}
	reopenedAgain, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopenedAgain.Pending()) != 0 || reopenedAgain.Records()[0].AcknowledgedAt.IsZero() {
		t.Fatalf("acknowledgement was not persisted: %+v", reopenedAgain.Records())
	}
}

func TestFileJournalCompactsOldAcknowledgedReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts", "journal.json")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	for index := 0; index < maxRetainedAcknowledgedReceipts+3; index++ {
		id := fmt.Sprintf("receipt-%03d", index)
		journal.records[id] = JournalRecord{Receipt: Receipt{ReceiptID: id},
			AcknowledgedAt: base.Add(time.Duration(index) * time.Second)}
	}
	journal.records["pending"] = JournalRecord{Receipt: Receipt{ReceiptID: "pending"}}
	if err := journal.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if got := len(journal.Records()); got != maxRetainedAcknowledgedReceipts+1 {
		t.Fatalf("records=%d, want %d", got, maxRetainedAcknowledgedReceipts+1)
	}
	if _, err := journal.Get("pending"); err != nil {
		t.Fatalf("pending receipt was pruned: %v", err)
	}
	if _, err := journal.Get("receipt-000"); !errors.Is(err, ErrReceiptNotFound) {
		t.Fatalf("oldest acknowledged receipt was retained: %v", err)
	}
}

func TestFileJournalMigratesLegacySnapshotOnce(t *testing.T) {
	receipt := signedJournalTestReceipt(t, "legacy-workload")
	path := filepath.Join(t.TempDir(), "receipts", "journal.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(fileSnapshot{Version: legacyJournalVersion,
		Records: map[string]JournalRecord{receipt.ReceiptID: {Receipt: receipt}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if pending := journal.Pending(); len(pending) != 1 || pending[0].ReceiptID != receipt.ReceiptID {
		t.Fatalf("pending=%+v", pending)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var header journalHeader
	if err := json.Unmarshal(data[:bytesIndexByte(t, data, '\n')], &header); err != nil || header.Version != journalVersion {
		t.Fatalf("migrated header=%+v err=%v", header, err)
	}
}

func TestFileJournalRecoversInterruptedFinalFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts", "journal.json")
	first := signedJournalTestReceipt(t, "first-workload")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Put(first); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"operation":"put"`); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Get(first.ReceiptID); err != nil {
		t.Fatal(err)
	}
	second := signedJournalTestReceipt(t, "second-workload")
	if _, err := reopened.Put(second); err != nil {
		t.Fatal(err)
	}
	final, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(final.Pending()); got != 2 {
		t.Fatalf("pending=%d, want 2", got)
	}
}

func TestFileJournalPutAppendsOnlyOneReceiptWithLargeBacklog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts", "journal.json")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 13_600; index++ {
		id := fmt.Sprintf("backlog-%05d", index)
		journal.records[id] = JournalRecord{Receipt: Receipt{ReceiptID: id}}
	}
	if err := journal.persistLocked(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Put(signedJournalTestReceipt(t, "new-workload")); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if growth := after.Size() - before.Size(); growth <= 0 || growth > 64<<10 {
		t.Fatalf("journal growth=%d, want one bounded append", growth)
	}
}

func signedJournalTestReceipt(t *testing.T, workloadID string) Receipt {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey)}
	now := time.Now().UTC()
	receipt, err := NewWorkloadReceipt(identity, privateKey, domain.Spec{WorkloadID: workloadID,
		AttemptID: "attempt-1", Identity: identity, Kind: domain.KindRoomMessage}, domain.Result{
		WorkloadID: workloadID, AttemptID: "attempt-1", State: domain.StateCompleted,
		StartedAt: now.Add(-time.Second), CompletedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func bytesIndexByte(t *testing.T, data []byte, value byte) int {
	t.Helper()
	for index, candidate := range data {
		if candidate == value {
			return index
		}
	}
	t.Fatal("byte not found")
	return 0
}

func TestRecorderReconcilesDurableWorkloadAndCommitsReceiptState(t *testing.T) {
	publicKey, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey)}
	now := time.Now().UTC()
	spec := domain.Spec{
		WorkloadID: "work", AttemptID: "attempt", Identity: identity, Kind: domain.KindTunnelTCP,
		Class: domain.ClassSession, Lease: domain.Lease{OfferExpiresAt: now.Add(time.Minute)}, Payload: json.RawMessage(`{}`),
	}
	result := domain.Result{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, State: domain.StateCompleted,
		StartedAt: now.Add(-time.Second), CompletedAt: now, Outputs: map[string]string{"connections": "3"}}
	store := runtime.NewMemoryStore()
	if err := store.Create(runtime.Record{Spec: spec, State: domain.StateCompleted, Result: &result}); err != nil {
		t.Fatal(err)
	}
	journal := NewMemoryJournal()
	recorder, err := NewRecorder(identity, privateKey, journal, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.ReconcileWorkloads(); err != nil {
		t.Fatal(err)
	}
	pending := recorder.Pending()
	if len(pending) != 1 || pending[0].Type != ReceiptTunnel {
		t.Fatalf("pending=%+v", pending)
	}
	if err := recorder.Acknowledge(pending[0].ReceiptID, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	record, _ := store.Get(spec.Key())
	if record.State != domain.StateReceiptCommitted {
		t.Fatalf("state=%s", record.State)
	}

	emptyJournal := NewMemoryJournal()
	recoveredRecorder, err := NewRecorder(identity, privateKey, emptyJournal, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := recoveredRecorder.ReconcileWorkloads(); err != nil {
		t.Fatal(err)
	}
	if len(emptyJournal.Records()) != 0 {
		t.Fatal("committed receipt was recreated")
	}
}

func TestCircuitReceiptDoesNotCommitCircuitSecret(t *testing.T) {
	publicKey, privateKey, _ := ed25519.GenerateKey(rand.Reader)
	identity := domain.Identity{WorkerID: "worker-1", OrchestratorID: "orchestrator-1", NodeID: nodeID(publicKey)}
	now := time.Now().UTC()
	plan := circuit.Plan{CircuitID: "circuit-1", WorkloadID: "work-1", PlanVersion: 2,
		Token: "top-secret-token", IssuedAt: now, ExpiresAt: now.Add(time.Minute),
		Peers: []circuit.Peer{{WorkerID: "worker-1", NodeID: identity.NodeID, Endpoint: "127.0.0.1:1"}}}
	receipt, err := NewCircuitReceipt(identity, privateKey, plan, "authorized", now, "")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(receipt)
	if string(encoded) == "" || contains(string(encoded), plan.Token) {
		t.Fatal("circuit secret leaked into receipt")
	}
}

func contains(value, fragment string) bool {
	for index := 0; index+len(fragment) <= len(value); index++ {
		if value[index:index+len(fragment)] == fragment {
			return true
		}
	}
	return false
}
