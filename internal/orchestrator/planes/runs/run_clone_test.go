//go:build unix

package runs

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/nats-io/nats.go"
)

const cloneProgram = `import json
import os
import shutil
import sys
import threading

sys.dont_write_bytecode = True

import beam_seat  # noqa: E402

STATE = os.path.join("state", "model.bin")
REQUESTS = os.path.join("state", "requests.log")


def note(kind, request_id):
    with open(REQUESTS, "a", encoding="ascii") as handle:
        handle.write(kind + " " + request_id + "\n")


def export(request_id, _for_seat):
    note("export", request_id)
    path = os.path.join("state", "export-" + request_id + ".bin")
    shutil.copyfile(STATE, path)
    return path


def install(request_id, path):
    note("import", request_id)
    shutil.copyfile(path, STATE + ".tmp")
    os.replace(STATE + ".tmp", STATE)


def serve_socket(seat):
    try:
        while True:
            seat.next_event()
    except beam_seat.SeatSocketClosed:
        pass


def main():
    out = sys.stdout.buffer
    sys.stdout = sys.stderr
    for line in sys.stdin.buffer:
        frame = json.loads(line)
        if frame["type"] == "init":
            os.makedirs("state", exist_ok=True)
            with open(STATE, "wb") as handle:
                handle.write(("state of " + frame["seat_id"] + "\n").encode("ascii") * 8192)
            seat = beam_seat.SeatSocket.from_init(frame)
            seat.on_export(export)
            seat.on_import(install)
            threading.Thread(target=serve_socket, args=(seat,), daemon=True).start()
            out.write(b'{"type":"ready","protocol":"member-run/v3"}\n')
            out.flush()
        elif frame["type"] == "shutdown":
            return


if __name__ == "__main__":
    main()
`

func cloneCode(t *testing.T) []byte {
	t.Helper()
	return actionArchive(t, [][2]string{{"main.py", cloneProgram}, {"beam_seat.py", stageFile(t, "beam_seat.py")}})
}

func cloneState(seatID string) []byte {
	return bytes.Repeat([]byte("state of "+seatID+"\n"), 8192)
}

func (g *streamGate) plane(messageType string, message map[string]any) {
	g.t.Helper()
	data, err := runcontrol.Encode(g.decode(messageType, message))
	if err != nil {
		g.t.Fatal(err)
	}
	g.run.handle(g.ctx, &nats.Msg{Subject: g.run.subject("runtime", messageType), Data: data})
}

func (g *streamGate) seatFile(seatID, path string) []byte {
	g.t.Helper()
	data, err := os.ReadFile(filepath.Join(runseat.WorkspaceDirectory(g.control.workers[g.placement[seatID]].scratch, g.attempts[seatID]), path))
	if err != nil {
		g.t.Fatal(err)
	}
	return data
}

func TestCloneJoinOverTheCircuit(t *testing.T) {
	gate := newStreamGateRunning(t, []string{"worker_a", "worker_b"}, cloneCode)
	source, clone := gateSeat(1), gateSeat(1)+"b"
	streams := gate.seatOffer().Streams
	gate.placeSeat(source, "att_1", "worker_a", 0, streams)
	gate.placeSeat(clone, "att_1b", "worker_b", 1, streams)
	for _, seatID := range []string{source, clone} {
		if ack := gate.run.handleSeatStart(gate.ctx, gate.seatStart(seatID)); !ack.Accepted {
			t.Fatalf("seat_start of %s refused: %+v", seatID, ack.Error)
		}
	}
	gate.entries(runcontrol.EntryMemberReady, 2, nil)
	gate.run.HandleExchangeOffer(gate.ctx, gate.exchangeOffer(false))
	if result := gate.admitted(); result["admitted"] != true {
		t.Fatalf("the exchange session is refused: %v", result)
	}

	state := cloneState(source)
	sum := sha256.Sum256(state)
	digest := hex.EncodeToString(sum[:])
	for _, messageID := range []string{"msg_export_1", "msg_export_2"} {
		gate.plane("clone_export", map[string]any{"type": "clone_export", "schema_version": runcontrol.MemberHostSchemaVersion,
			"message_id": messageID, "run_id": gateRun, "seat_id": source, "epoch": 1, "request_id": "cl_gate", "for_seat": clone})
	}
	exported := gate.entries(runcontrol.EntryCloneExported, 1, nil)[0]
	var exportedPayload runcontrol.CloneExported
	if err := json.Unmarshal(exported.Payload, &exportedPayload); err != nil {
		t.Fatal(err)
	}
	want := runcontrol.CloneExported{SeatID: source, RequestID: "cl_gate", ForSeat: clone,
		Artifact: runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: int64(len(state)), MediaType: "application/octet-stream"}}
	if exportedPayload != want || exported.Author.Kind != "orchestrator" || exported.Author.SeatID != source || exported.Epoch != 1 {
		t.Fatalf("clone.exported %+v by %+v at epoch %d", exportedPayload, exported.Author, exported.Epoch)
	}
	if held := gate.seatFile(source, runseat.ArtifactPath(digest)); !bytes.Equal(held, state) {
		t.Fatal("the source does not hold its exported state at artifacts/<sha256>")
	}

	path := "inputs/" + digest
	for _, messageID := range []string{"msg_import_1", "msg_import_2"} {
		gate.plane("clone_import", map[string]any{"type": "clone_import", "schema_version": runcontrol.MemberHostSchemaVersion,
			"message_id": messageID, "run_id": gateRun, "seat_id": clone, "epoch": 2,
			"self":       map[string]any{"kind": "seat", "seat_id": clone, "backend": "external-workers", "hotkey": strings.ToLower(gateHotkey)},
			"request_id": "cl_gate", "from_seat": source, "path": path,
			"artifact": map[string]any{"sha256": digest, "size_bytes": len(state), "media_type": "application/octet-stream",
				"location": map[string]any{"kind": "seat-workspace", "hotkey": strings.ToLower(gateHotkey), "attempt_id": gate.attempts[source],
					"path": runseat.ArtifactPath(digest)}}})
	}
	imported := gate.entries(runcontrol.EntryCloneImported, 1, nil)[0]
	var importedPayload runcontrol.CloneImported
	if err := json.Unmarshal(imported.Payload, &importedPayload); err != nil {
		t.Fatal(err)
	}
	if importedPayload != (runcontrol.CloneImported{SeatID: clone, RequestID: "cl_gate", FromSeat: source, Artifact: want.Artifact}) ||
		imported.Author.SeatID != clone || imported.Epoch != 2 {
		t.Fatalf("clone.imported %+v by %+v at epoch %d", importedPayload, imported.Author, imported.Epoch)
	}
	if staged := gate.seatFile(clone, path); !bytes.Equal(staged, state) {
		t.Fatal("the clone's staged state is not the source's")
	}
	if installed := gate.seatFile(clone, "state/model.bin"); !bytes.Equal(installed, state) {
		t.Fatal("the clone's program did not import the source's state")
	}

	time.Sleep(time.Second)
	if requests := string(gate.seatFile(source, "state/requests.log")); requests != "export cl_gate\n" {
		t.Fatalf("the source's program answered %q", requests)
	}
	if requests := string(gate.seatFile(clone, "state/requests.log")); requests != "import cl_gate\n" {
		t.Fatalf("the clone's program answered %q", requests)
	}
	for _, kind := range []string{runcontrol.EntryCloneExported, runcontrol.EntryCloneImported} {
		if entries := gate.entries(kind, 1, nil); len(entries) != 1 {
			t.Fatalf("%d %s entries", len(entries), kind)
		}
	}
}

func TestCloneEntries(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	run := &RunConnector{key: key, keyID: "rk_clone", seats: map[string]*runSeat{}, outbox: map[string][]*runEntry{}, epochs: map[string]int64{}}
	start := &runcontrol.SeatStart{HostHeader: runcontrol.HostHeader{RunID: "drun_clone"}, SeatID: "seat_new", PlanHash: gatePlanSum, Epoch: 1,
		Holder: runcontrol.SeatHolder{Kind: "orchestrator", Hotkey: "hotkey", AttemptID: "att_new"}}
	run.seats[runSeatKey("drun_clone", "seat_new")] = &runSeat{runID: "drun_clone", seatID: "seat_new", attemptID: "att_new", start: start}
	run.observeEpoch("drun_clone", 4)
	artifact := runcontrol.ArtifactDigest{SHA256: strings.Repeat("c", 64), SizeBytes: 42, MediaType: "application/octet-stream"}
	for seq := range int64(2) {
		run.handleEvent("drun_clone", "seat_new", runseat.Event{Seq: seq + 1, Kind: runseat.EventCloneImported,
			CloneImported: &runcontrol.CloneImported{SeatID: "seat_other", RequestID: "cl_1", FromSeat: "seat_src", Artifact: artifact}})
	}
	entries := run.outbox["drun_clone"]
	if len(entries) != 2 || entries[0].item.BodyHash == "" {
		t.Fatalf("%d entries", len(entries))
	}
	ids := map[string]bool{}
	for _, signed := range entries {
		entry, err := runcontrol.DecodeEntry(mustBase64(t, signed.item.BodyBase64))
		if err != nil {
			t.Fatal(err)
		}
		var payload runcontrol.CloneImported
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if entry.Kind != runcontrol.EntryCloneImported || entry.Epoch != 4 || entry.Author.SeatID != "seat_new" ||
			payload != (runcontrol.CloneImported{SeatID: "seat_new", RequestID: "cl_1", FromSeat: "seat_src", Artifact: artifact}) {
			t.Fatalf("entry %s at epoch %d by %+v: %+v", entry.Kind, entry.Epoch, entry.Author, payload)
		}
		ids[entry.EntryID] = true
	}
	if len(ids) != 1 {
		t.Fatalf("one request's reports have entry ids %v", ids)
	}
}
