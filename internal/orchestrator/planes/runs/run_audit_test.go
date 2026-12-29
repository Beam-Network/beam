//go:build unix

package runs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const auditRetain = 4

func (g *streamGate) heldFile(seatID, path string) []byte {
	g.t.Helper()
	file := filepath.Join(runseat.WorkspaceDirectory(g.control.workers[g.placement[seatID]].scratch, g.attempts[seatID]), path)
	deadline := time.Now().Add(30 * time.Second)
	for {
		data, err := os.ReadFile(file)
		if err == nil {
			return data
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("%s holds no %s: %v", seatID, path, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func auditExportOf(seatID string, receipts int64, batch runcontrol.ArtifactDigest, positions []int64) map[string]any {
	return map[string]any{"type": "audit_export", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_ax_" + seatID + "_" + strconv.FormatInt(receipts, 10),
		"run_id": gateRun, "seat_id": seatID, "epoch": 1, "lane": gateLane, "to": nextSeat(seatID), "receipts": receipts,
		"batch": map[string]any{"sha256": batch.SHA256, "size_bytes": batch.SizeBytes, "media_type": batch.MediaType}, "positions": positions}
}

func nextSeat(seatID string) string {
	shard, _ := strconv.Atoi(seatID[len("seat_stage_"):])
	return gateSeat(shard + 1)
}

func TestWorkerAuditExports(t *testing.T) {
	gate := newStreamGate(t, []string{"worker_gate"})
	gate.retain = &runcontrol.StreamRetain{Frames: auditRetain, MaxBytes: 1 << 20, Seconds: 600}
	gate.place(map[string]string{gateSeat(0): "worker_gate", gateSeat(1): "worker_gate", gateSeat(2): "worker_gate"}, true)
	gate.start()
	gate.round(1)
	entry := gate.entries(runcontrol.EntryStreamReceipts, 1, func(entry *runcontrol.Entry) bool {
		var payload runcontrol.StreamReceipts
		return json.Unmarshal(entry.Payload, &payload) == nil && rowsCover(payload)
	})[0]
	var receipts runcontrol.StreamReceipts
	if err := json.Unmarshal(entry.Payload, &receipts); err != nil {
		t.Fatal(err)
	}

	batch := gate.heldFile(receipts.SeatID, runseat.ArtifactPath(receipts.Batch.Artifact.SHA256))
	for _, sender := range []string{gateSeat(0), gateSeat(1)} {
		if held := gate.heldFile(sender, runseat.ArtifactPath(receipts.Batch.Artifact.SHA256)); !bytes.Equal(held, batch) {
			t.Fatalf("%s holds another batch", sender)
		}
	}
	const sequence = 41
	all := []int64{0, 1, 2, 3, 4, 5, 6, 7}
	for _, sender := range []string{gateSeat(0), gateSeat(1)} {
		message := auditExportOf(sender, sequence, receipts.Batch.Artifact, all)
		gate.plane("audit_export", message)
		gate.plane("audit_export", message)
	}
	exported := gate.entries(runcontrol.EntryStreamExported, 2, nil)
	if len(exported) != 2 {
		t.Fatalf("%d stream.exported entries", len(exported))
	}
	root := receipts.Batch.MerkleRoot
	for _, entry := range exported {
		var payload runcontrol.StreamExported
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if entry.Author.Kind != "orchestrator" || entry.Author.SeatID != payload.SeatID || payload.To != nextSeat(payload.SeatID) || payload.Receipts != sequence ||
			payload.Artifact == nil || payload.Artifact.MediaType != runstream.AuditExportMediaType || len(payload.Frames) != auditRetain {
			t.Fatalf("stream.exported by %+v: %+v", entry.Author, payload)
		}
		for at, frame := range payload.Frames {
			if frame.Position != int64(gateFrames-auditRetain+at) || frame.Seq != frame.Position+1 {
				t.Fatalf("%s's exported frame %d: %+v", payload.SeatID, at, frame)
			}
		}
		data := gate.heldFile(payload.SeatID, runseat.ArtifactPath(payload.Artifact.SHA256))
		index, payloads, issues := runstream.ReadAuditExport(bytes.NewReader(data), int64(len(data)))
		if len(issues) > 0 {
			t.Fatal(issues)
		}
		row := runstream.AuditRow{RunID: gateRun, Lane: gateLane, From: payload.SeatID, To: payload.To, Receipts: sequence, Frames: gateFrames, MerkleRoot: root,
			Positions: []uint64{0, 1, 2, 3, 4, 5, 6, 7}}
		if problems := runstream.VerifyAuditExport(index, payloads, row); len(problems) > 0 || !slices.Equal(index.Unavailable, []uint64{0, 1, 2, 3}) {
			t.Fatalf("%s's export: %q, unavailable %v", payload.SeatID, problems, index.Unavailable)
		}
		if _, err := os.Stat(filepath.Join(runseat.WorkspaceDirectory(gate.control.workers[gate.placement[payload.SeatID]].scratch, gate.attempts[payload.SeatID]),
			runseat.LaneAuditPath("msg_ax_"+payload.SeatID+"_41"))); !os.IsNotExist(err) {
			t.Fatalf("%s's export stays in its workspace: %v", payload.SeatID, err)
		}
	}

	unknown := runcontrol.ArtifactDigest{SHA256: "0000000000000000000000000000000000000000000000000000000000000000", SizeBytes: 10, MediaType: runstream.BatchMediaType}
	gate.plane("audit_export", auditExportOf(gateSeat(0), sequence+1, unknown, []int64{0}))
	var empty runcontrol.StreamExported
	gate.entries(runcontrol.EntryStreamExported, 1, func(entry *runcontrol.Entry) bool {
		return json.Unmarshal(entry.Payload, &empty) == nil && empty.Receipts == sequence+1
	})
	if empty.SeatID != gateSeat(0) || empty.Artifact != nil || len(empty.Frames) != 0 {
		t.Fatalf("stream.exported without a batch held: %+v", empty)
	}
}

func TestAuditedSenders(t *testing.T) {
	audited := &runcontrol.SeatOfferStreams{Lanes: map[string]runcontrol.StreamLane{"fwd": {Audit: &runcontrol.StreamAudit{SampleRate: 0.5}}, "bwd": {}}}
	holders := map[string]runSeat{"a": {offerStreams: audited}, "b": {offerStreams: audited}, "c": {}}
	rows := []runcontrol.StreamReceiptRow{
		{SeatID: "a", Lane: "fwd", Peer: "b", Dir: runcontrol.StreamDirOut},
		{SeatID: "a", Lane: "fwd", Peer: "c", Dir: runcontrol.StreamDirOut},
		{SeatID: "b", Lane: "fwd", Peer: "a", Dir: runcontrol.StreamDirIn},
		{SeatID: "b", Lane: "bwd", Peer: "a", Dir: runcontrol.StreamDirOut},
		{SeatID: "c", Lane: "fwd", Peer: "a", Dir: runcontrol.StreamDirOut},
	}
	if got := auditedSenders(rows, holders); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("audited senders %v", got)
	}
}
