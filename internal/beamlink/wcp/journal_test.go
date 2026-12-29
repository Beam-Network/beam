package wcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	orchestratordomain "github.com/Beam-Network/beam/internal/orchestrator/domain"
	orchestratorregistry "github.com/Beam-Network/beam/internal/orchestrator/registry"
)

func journalCircuitEvent(eventID, workloadID string) JournalEvent {
	plan := circuit.Plan{CircuitID: "circuit-" + eventID, WorkloadID: workloadID, PlanVersion: 1}
	return JournalEvent{EventID: eventID, Type: TypeCircuitUpsert, WorkloadID: workloadID, CircuitPlan: &plan}
}

func TestFileJournalPersistsAndDeduplicatesEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wcp", "events.jsonl")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	event := journalCircuitEvent("circuit-1", "work-1")
	if appended, err := journal.Append(event); err != nil || !appended {
		t.Fatalf("first append=%v err=%v", appended, err)
	}
	if appended, err := journal.Append(event); err != nil || appended {
		t.Fatalf("duplicate append=%v err=%v", appended, err)
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Events()) != 1 {
		t.Fatalf("events=%+v", reopened.Events())
	}
}

func TestFileJournalReopensFrameSizedHTMLCharacters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wcp", "events.jsonl")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("<>&", (maxFrameBytes-4096)/6)
	if appended, err := journal.Append(journalCircuitEvent("circuit-1", body)); err != nil || !appended {
		t.Fatalf("append=%v err=%v", appended, err)
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	events := reopened.Events()
	if len(events) != 1 || events[0].CircuitPlan == nil || events[0].CircuitPlan.WorkloadID != body {
		t.Fatalf("reopened %d events without the original circuit plan", len(events))
	}
}

func TestFileJournalRefusesEventAboveLineLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wcp", "events.jsonl")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Append(journalCircuitEvent("circuit-1", "work-1")); err != nil {
		t.Fatal(err)
	}
	oversized := journalCircuitEvent("circuit-2", strings.Repeat("a", maxJournalLineBytes))
	if appended, err := journal.Append(oversized); err == nil || appended {
		t.Fatalf("oversized append=%v err=%v", appended, err)
	}
	if len(journal.Events()) != 1 {
		t.Fatalf("events=%d", len(journal.Events()))
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if events := reopened.Events(); len(events) != 1 || events[0].EventID != "circuit-1" {
		t.Fatalf("events=%+v", events)
	}
}

func TestFileJournalDropsIncompleteLastLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wcp", "events.jsonl")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"circuit-1", "circuit-2"} {
		if _, err := journal.Append(journalCircuitEvent(id, "work-1")); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"event_id":"circuit-3","type":"circ`); err != nil {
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
	if len(reopened.Events()) != 2 {
		t.Fatalf("events=%+v", reopened.Events())
	}
	if appended, err := reopened.Append(journalCircuitEvent("circuit-3", "work-1")); err != nil || !appended {
		t.Fatalf("append=%v err=%v", appended, err)
	}
	final, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	events := final.Events()
	if len(events) != 3 || events[0].EventID != "circuit-1" || events[1].EventID != "circuit-2" || events[2].EventID != "circuit-3" {
		t.Fatalf("events=%+v", events)
	}
}

func TestFileJournalKeepsOnlyCircuitEventsOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wcp", "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	circuitLine := `{"event_id":"circuit-1","type":"circuit.upsert","recorded_at":"2026-10-01T00:00:00Z","workload_id":"work-1","circuit_plan":{"circuit_id":"circuit-1","workload_id":"work-1","plan_version":1}}` + "\n"
	legacy := `{"event_id":"offer-1","worker_id":"worker-1","type":"workload.offer","recorded_at":"2026-10-01T00:00:00Z","workload_id":"work-1"}` + "\n" +
		circuitLine +
		`{"event_id":"result-1","worker_id":"worker-1","type":"workload.result","recorded_at":"2026-10-01T00:00:00Z","workload_id":"work-1","result":{"workload_id":"work-1"}}` + "\n" +
		`{"event_id":"receipt-1","worker_id":"worker-1","type":"evidence.receipt","recorded_at":"2026-10-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if events := journal.Events(); len(events) != 1 || events[0].EventID != "circuit-1" || events[0].CircuitPlan == nil {
		t.Fatalf("events=%+v", events)
	}
	compacted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(compacted) != circuitLine {
		t.Fatalf("compacted journal=%q", compacted)
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if events := reopened.Events(); len(events) != 1 || events[0].EventID != "circuit-1" {
		t.Fatalf("reopened events=%+v", events)
	}
}

func TestServerRestoresCircuitRevocationTombstone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wcp", "events.jsonl")
	journal, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	token, err := circuit.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	plan := circuit.Plan{
		CircuitID: "circuit-restored", WorkloadID: "work-restored", PlanVersion: 3, Token: token,
		ExpiresAt: time.Now().Add(time.Hour), Peers: []circuit.Peer{
			{WorkerID: "worker-a", NodeID: "node-a", Endpoint: "127.0.0.1:9001"},
			{WorkerID: "worker-b", NodeID: "node-b", Endpoint: "127.0.0.1:9002"},
		},
	}
	revocation := circuit.Revocation{CircuitID: plan.CircuitID, PlanVersion: 4, Reason: "done"}
	if _, err := journal.Append(JournalEvent{
		EventID: "upsert", Type: TypeCircuitUpsert, CircuitPlan: &plan,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Append(JournalEvent{
		EventID: "revoke", Type: TypeCircuitRevoke, CircuitPlan: &plan, CircuitRevocation: &revocation,
	}); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := orchestratorregistry.New(orchestratordomain.Orchestrator{OrchestratorID: "orchestrator", Hotkey: "hotkey"})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServerWithJournal("orchestrator", registry, 1, reopened)
	if err != nil {
		t.Fatal(err)
	}
	if _, active := server.circuits[plan.CircuitID]; active {
		t.Fatal("revoked circuit was restored as active")
	}
	if restored := server.revoked[plan.CircuitID]; restored.Revocation.PlanVersion != revocation.PlanVersion {
		t.Fatalf("restored revocation=%+v", restored)
	}
}
