//go:build unix

package seat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

type handoffSeat struct {
	session  *seatSession
	state    []byte
	requests chan string
	imported chan []byte
}

const handoffRun = "drun_clone"

func newHandoffSeat(t *testing.T, lanes *lanes.SeatLanes, scratch, seatID, attemptID string) *handoffSeat {
	t.Helper()
	ctx := context.Background()
	host := &seatHost{seat: runseat.Seat{RunID: handoffRun, SeatID: seatID, AttemptID: attemptID, Hotkey: "hotkey_clone", Lifetime: "session"},
		directory: runseat.SeatDirectory(scratch, attemptID), workspace: runseat.WorkspaceDirectory(scratch, attemptID),
		inbox: runseat.InboxDirectory(scratch, attemptID), lanes: lanes, done: make(chan struct{})}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	ref := runseat.LaneSeat{RunID: handoffRun, SeatID: seatID, AttemptID: attemptID}
	if err := lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: handoffRun, SeatID: seatID, AttemptID: attemptID, Workspace: host.workspace,
		Streams: handoffStreams(t)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = lanes.DetachLanes(ctx, ref) })
	session := &seatSession{host: host}
	session.lanes = &laneSeat{seat: host, host: lanes, fail: session.fail, ref: ref}
	seat := &handoffSeat{session: session, state: bytes.Repeat([]byte("state of "+seatID+"\n"), 4096),
		requests: make(chan string, 8), imported: make(chan []byte, 8)}
	go seat.play(t, dialSeatSocket(t, runseat.LaneSocketPath(host.workspace)))
	return seat
}

func handoffStreams(t *testing.T) runseat.Streams {
	t.Helper()
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	seed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(seed)
	return runseat.Streams{SeatOfferStreams: runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(public)},
		Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
			Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 1024, WindowFrames: 2, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 16, EverySeconds: 30}}},
		Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 2}}, LaneKey: hex.EncodeToString(seed)}
}

func dialSeatSocket(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	wd, _ := os.Getwd()
	if err := os.Chdir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Base(path), Net: "unix"})
	_ = os.Chdir(wd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (s *handoffSeat) play(t *testing.T, conn *net.UnixConn) {
	answer := func(header map[string]any) {
		record, err := runstream.EncodeSocketRecord(header, nil)
		if err == nil {
			_, err = conn.Write(record)
		}
		if err != nil {
			t.Errorf("answer %v: %v", header["type"], err)
		}
	}
	workspace := s.session.host.workspace
	for {
		header, _, err := runstream.ReadSocketRecord(conn, 0)
		if err != nil {
			return
		}
		_, message, issues := runstream.DecodeSocketHeader(header, runstream.SocketFromHost)
		if len(issues) > 0 {
			t.Errorf("host record %s: %v", header, issues)
			return
		}
		switch request := message.(type) {
		case *runstream.SocketExportRequest:
			s.requests <- "export " + request.RequestID + " for " + request.ForSeat
			path := "state/export-" + request.RequestID + ".bin"
			if request.RequestID == "cl_missing" {
				path = "state/missing.bin"
			} else if err := os.MkdirAll(filepath.Join(workspace, "state"), 0o755); err != nil {
				t.Error(err)
			} else if err := os.WriteFile(filepath.Join(workspace, path), s.state, 0o644); err != nil {
				t.Error(err)
			}
			answer(map[string]any{"type": runstream.SocketExportDoneType, "request_id": request.RequestID, "path": path})
		case *runstream.SocketImportRequest:
			s.requests <- "import " + request.RequestID + " at " + request.Path
			data, err := os.ReadFile(filepath.Join(workspace, request.Path))
			if err != nil {
				t.Error(err)
			}
			s.imported <- data
			answer(map[string]any{"type": runstream.SocketImportDoneType, "request_id": request.RequestID})
		}
	}
}

func (s *handoffSeat) events(kind string) []runseat.Event {
	host := s.session.host
	host.mu.Lock()
	defer host.mu.Unlock()
	var found []runseat.Event
	for _, event := range host.state.Events {
		if event.Kind == kind {
			found = append(found, event)
		}
	}
	return found
}

func (s *handoffSeat) event(t *testing.T, kind string) *runseat.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if found := s.events(kind); len(found) > 0 {
			return &found[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s event", kind)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *handoffSeat) request(t *testing.T) string {
	t.Helper()
	select {
	case request := <-s.requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("the program got no request")
		return ""
	}
}

func TestSessionCloneHandoff(t *testing.T) {

	root, err := os.MkdirTemp("", "bh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	lanes, err := lanes.NewSeatLanes(root, "node_clone_test", nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	source := newHandoffSeat(t, lanes, root, "seat_src", "att_src")
	clone := newHandoffSeat(t, lanes, root, "seat_new", "att_new")

	export := runseat.Message{Type: runseat.MessageCloneExport, CloneExport: &runcontrol.CloneExport{SeatID: "seat_src", Epoch: 3,
		RequestID: "cl_1", ForSeat: "seat_new"}}
	source.session.handle(ctx, export)
	source.session.handle(ctx, export)
	if request := source.request(t); request != "export cl_1 for seat_new" {
		t.Fatalf("the program got %q", request)
	}
	sum := sha256.Sum256(source.state)
	digest := hex.EncodeToString(sum[:])
	exported := source.event(t, runseat.EventCloneExported).CloneExported
	want := runcontrol.CloneExported{SeatID: "seat_src", RequestID: "cl_1", ForSeat: "seat_new",
		Artifact: runcontrol.ArtifactDigest{SHA256: digest, SizeBytes: int64(len(source.state)), MediaType: "application/octet-stream"}}
	if exported == nil || *exported != want {
		t.Fatalf("exported %+v", exported)
	}
	if held, err := os.ReadFile(filepath.Join(source.session.host.artifacts, digest)); err != nil || !bytes.Equal(held, source.state) {
		t.Fatalf("the source holds no exported state: %v", err)
	}
	select {
	case request := <-source.requests:
		t.Fatalf("the re-sent message reached the program: %q", request)
	case <-time.After(200 * time.Millisecond):
	}

	delivered := filepath.Join(clone.session.host.workspace, "inputs", digest)
	if err := os.MkdirAll(filepath.Dir(delivered), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(delivered, source.state, 0o644); err != nil {
		t.Fatal(err)
	}
	importing := func(requestID, sha string) runseat.Message {
		return runseat.Message{Type: runseat.MessageCloneImport, CloneImport: &runcontrol.CloneImport{SeatID: "seat_new", Epoch: 3,
			Self:      runcontrol.Endpoint{Kind: "seat", SeatID: "seat_new", Backend: "external-workers", Hotkey: "hotkey_clone"},
			RequestID: requestID, FromSeat: "seat_src", Path: "state/import.bin",
			Artifact: runcontrol.ArtifactRef{SHA256: sha, SizeBytes: int64(len(source.state)), MediaType: "application/octet-stream",
				Location: runcontrol.Location{Kind: "seat-workspace", Hotkey: "hotkey_clone", AttemptID: "att_new", Path: "inputs/" + sha}}}}
	}
	clone.session.handle(ctx, importing("cl_1", digest))
	clone.session.handle(ctx, importing("cl_1", digest))
	if request := clone.request(t); request != "import cl_1 at state/import.bin" {
		t.Fatalf("the program got %q", request)
	}
	if data := <-clone.imported; !bytes.Equal(data, source.state) {
		t.Fatal("the program read another state")
	}
	imported := clone.event(t, runseat.EventCloneImported).CloneImported
	if imported == nil || *imported != (runcontrol.CloneImported{SeatID: "seat_new", RequestID: "cl_1", FromSeat: "seat_src", Artifact: want.Artifact}) {
		t.Fatalf("imported %+v", imported)
	}

	source.session.handle(ctx, runseat.Message{Type: runseat.MessageCloneExport, CloneExport: &runcontrol.CloneExport{SeatID: "seat_src",
		Epoch: 3, RequestID: "cl_missing", ForSeat: "seat_new"}})
	if request := source.request(t); request != "export cl_missing for seat_new" {
		t.Fatalf("the program got %q", request)
	}
	wrong := hex.EncodeToString(bytes.Repeat([]byte{0xab}, sha256.Size))
	if err := os.WriteFile(filepath.Join(clone.session.host.workspace, "inputs", wrong), source.state, 0o644); err != nil {
		t.Fatal(err)
	}
	clone.session.handle(ctx, importing("cl_2", wrong))
	select {
	case request := <-clone.requests:
		t.Fatalf("a state that failed its staging reached the program: %q", request)
	case <-time.After(500 * time.Millisecond):
	}
	if exports, imports := len(source.events(runseat.EventCloneExported)), len(clone.events(runseat.EventCloneImported)); exports != 1 || imports != 1 {
		t.Fatalf("%d clone_exported and %d clone_imported events", exports, imports)
	}
}

func loopbackDirectories() *lanes.SeatDirectories {
	return lanes.NewSeatDirectories(nil, []string{"127.0.0.1"})
}
