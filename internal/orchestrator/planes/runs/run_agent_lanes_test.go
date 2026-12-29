//go:build unix

package runs

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
)

const agentHostID = "agent_web01"

func agentLaneStreams(engine ed25519.PrivateKey) *runcontrol.SeatOfferStreams {
	lane := func(from, to string) runcontrol.StreamLane {
		return runcontrol.StreamLane{From: from, To: to, Mode: "frames", Pair: runcontrol.PairRule{All: true}, Choose: runcontrol.StreamChooser{Kind: "fixed"},
			FrameMaxBytes: 1024, WindowFrames: 4, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 256, EverySeconds: 30}}
	}
	return &runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: crossEngine, PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes:     map[string]runcontrol.StreamLane{"feed": lane("head", "stage"), "out": lane("stage", "head")},
		Limits:    &runcontrol.StreamLimits{Lanes: 2, Degree: 2}}
}

func TestOrchestratorBooksWorkerTLSReceipts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	agentPublic, agentKey, _ := ed25519.GenerateKey(rand.Reader)
	o := newCrossOrchestrator(t, ctx, "5agenttls", "worker_a")
	worker := o.workers["worker_a"]
	server := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	worker.lanes.AttachServer(server)
	streams := agentLaneStreams(engine)
	o.hold("seat_stage", "worker_a", streams)

	deadline := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var grants []runstream.PairGrant
	for _, pair := range [][3]string{{"feed", "seat_head", "seat_stage"}, {"out", "seat_stage", "seat_head"}} {
		grants = append(grants, runstream.SignGrant(runstream.PairGrant{RunID: crossRun, Epoch: 1, Lane: pair[0], FromSeat: pair[1], ToSeat: pair[2],
			Carrier: runstream.CarrierWorkerTLS, NotAfter: deadline}, crossEngine, engine))
	}
	token := crossToken(t)
	digest := sha256.Sum256([]byte(token))
	ref, document := seatDirectory(t, crossRun, agentDirectory())
	message := agentSeatStreams(t, ref, grants, map[string]any{"lane_peers": []any{map[string]any{"seat_id": "seat_head", "host": agentHostID,
		"public_key": base64.StdEncoding.EncodeToString(agentPublic),
		"ticket":     map[string]any{"ticket_id": "lt-head", "sha256": hex.EncodeToString(digest[:]), "expires_at": deadline}}}})

	o.run.mu.Lock()
	seat := *o.run.seats[runSeatKey(crossRun, "seat_stage")]
	o.run.mu.Unlock()
	laneStreams, code, detail := o.run.seatStreams(&runcontrol.SeatStart{HostHeader: runcontrol.HostHeader{RunID: crossRun}, EngineKeyID: crossEngine}, seat)
	if code != "" {
		t.Fatalf("%s: %s", code, detail)
	}
	attempt := "att_seat_stage"
	workspace := runseat.WorkspaceDirectory(worker.scratch, attempt)
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := worker.lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: crossRun, SeatID: "seat_stage", AttemptID: attempt, Workspace: workspace,
		Streams: *laneStreams}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		worker.lanes.DetachLanes(context.Background(), runseat.LaneSeat{RunID: crossRun, SeatID: "seat_stage", AttemptID: attempt})
	})
	o.run.mu.Lock()
	forwarded := o.run.laneStreamsLocked(message)
	o.run.mu.Unlock()
	if err := worker.lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: crossRun, SeatID: "seat_stage", AttemptID: attempt, Streams: *forwarded.SeatStreams,
		Peers: forwarded.LanePeers, Circuit: forwarded.Circuit}); err != nil {
		t.Fatal(err)
	}
	stage := connectLaneProgram(t, workspace)
	mounted, err := worker.lanes.MountLanes(ctx, runseat.LaneSeat{RunID: crossRun, SeatID: "seat_stage", AttemptID: attempt})
	if err != nil || mounted.Runtime == nil {
		t.Fatalf("mount %+v: %v", mounted, err)
	}
	runtime := *mounted.Runtime

	laneKey := o.run.laneKey(crossRun, "worker_a").Public().(ed25519.PublicKey)
	specs := []runstream.LaneSpec{}
	for _, name := range []string{"feed", "out"} {
		lane := streams.Lanes[name]
		specs = append(specs, runstream.LaneSpec{LaneConfig: runstream.LaneConfig{Name: name, Mode: runstream.ModeFrames, FrameMaxBytes: lane.FrameMaxBytes,
			WindowFrames: lane.WindowFrames, Resume: time.Duration(lane.ResumeSeconds) * time.Second, ReceiptEveryFrames: lane.Receipts.EveryFrames,
			ReceiptEvery: time.Duration(lane.Receipts.EverySeconds) * time.Second}, From: lane.From, To: lane.To, Choose: runstream.Chooser{Kind: "fixed"}})
	}
	agent, err := runstream.NewLanes(runstream.LanesConfig{
		Host: runstream.HostConfig{RunID: crossRun, HostID: agentHostID, Tick: 10 * time.Millisecond,
			Keys: runstream.StaticKeys{Private: map[string]ed25519.PrivateKey{"seat_head": agentKey},
				Public: map[string]ed25519.PublicKey{"seat_head": agentPublic, "seat_stage": laneKey},
				Engine: map[string]ed25519.PublicKey{crossEngine: engine.Public().(ed25519.PublicKey)}}},
		Lanes: specs,
		HostOf: func(seatID string) (string, bool) {
			if seatID == "seat_stage" {
				return runtime.Host, true
			}
			return agentHostID, seatID == "seat_head"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agent.Close)
	agentWorkspace, err := os.MkdirTemp("", "ba")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(agentWorkspace) })
	if _, err := agent.AttachSeat("seat_head", agentWorkspace); err != nil {
		t.Fatal(err)
	}
	head := connectLaneProgram(t, agentWorkspace)
	if err := agent.Apply("seat_head", runstream.Directory{Epoch: 1, Document: document,
		Seats: []runstream.DirectorySeat{{SeatID: "seat_head", Role: "head", Groups: map[string]string{}}, {SeatID: "seat_stage", Role: "stage", Groups: map[string]string{}}},
		Pairs: []runstream.LanePair{{Lane: "feed", From: "seat_head", To: "seat_stage"}, {Lane: "out", From: "seat_stage", To: "seat_head"}}}, grants); err != nil {
		t.Fatal(err)
	}
	conn := dialRunStreams(t, runtime, token)
	if err := agent.Attach(runtime.Host, runstream.CarrierWorkerTLS, conn); err != nil {
		t.Fatal(err)
	}

	for _, program := range []*laneProgram{head, stage} {
		program.write(runstream.SocketRead{Type: runstream.SocketReadType, Frames: runstream.SocketMaxReadFrames}, nil)
	}
	head.sendOn("feed", []byte("activations for the stage"))
	if frame := stage.next(runstream.SocketFrameType); frame.header["from"] != "seat_head" || string(frame.payload) != "activations for the stage" {
		t.Fatalf("the stage read %v %q", frame.header, frame.payload)
	}
	stage.sendOn("out", []byte("gradients for the head"))
	if frame := head.next(runstream.SocketFrameType); frame.header["from"] != "seat_stage" || string(frame.payload) != "gradients for the head" {
		t.Fatalf("the head read %v %q", frame.header, frame.payload)
	}
	agent.Flush("seat_head")
	state, err := worker.lanes.LaneState(ctx, runseat.LaneSeat{RunID: crossRun, SeatID: "seat_stage", AttemptID: attempt, Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	settle, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	if err := agent.Settle(settle, "seat_head"); err != nil {
		t.Fatal(err)
	}
	if len(state.Receipts) != 2 {
		t.Fatalf("the Worker seat booked %+v, want its feed and out receipts", state.Receipts)
	}

	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	keyOf := map[string]ed25519.PublicKey{"seat_head": agentPublic, "seat_stage": laneKey}
	reported := append([]runseat.BookedReceipt(nil), state.Receipts...)
	receipts := []runstream.Receipt{}
	for _, booked := range state.Receipts {
		receipts = append(receipts, booked.Receipt)
		forged := booked
		signature := runstream.SignReceipt(crossRun, forged.Receipt, otherKey)
		agentSends := forged.Receipt.FromSeat == "seat_head"
		if agentSends {
			forged.Receipt.SigSender = signature
		} else {
			forged.Receipt.SigReceiver = &signature
		}
		sender, receiver := runstream.VerifyReceipt(crossRun, forged.Receipt, keyOf[forged.Receipt.FromSeat], keyOf[forged.Receipt.ToSeat])
		if sender == agentSends || receiver != agentSends {
			t.Fatalf("the forged receipt %+v: sender %v, receiver %v", forged.Receipt, sender, receiver)
		}
		reported = append(reported, forged)
	}
	o.run.takeStreamReceipts(seat, &runseat.StreamReceiptsEvent{Round: 1, Receipts: reported})
	runstream.SortReceipts(receipts)
	root, err := runstream.ReceiptBatchRoot(receipts)
	if err != nil {
		t.Fatal(err)
	}
	entry := crossReceiptsEntry(t, o)
	var payload runcontrol.StreamReceipts
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if entry.Author.SeatID != "seat_stage" || payload.SeatID != "seat_stage" || payload.Batch.MerkleRoot != root || len(payload.Lanes) != 2 {
		t.Fatalf("stream.receipts: author %+v, %+v", entry.Author, payload)
	}
	want := map[string]string{"feed": runcontrol.StreamDirIn, "out": runcontrol.StreamDirOut}
	for _, row := range payload.Lanes {
		if row.SeatID != "seat_stage" || row.Peer != "seat_head" || row.Dir != want[row.Lane] || row.Frames != 1 || row.Lost != 0 {
			t.Fatalf("row %+v", row)
		}
	}
}

func agentDirectory() map[string]any {
	return map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": crossRun, "epoch": 1, "shards": map[string]any{},
		"seats": []any{
			map[string]any{"seat_id": "seat_head", "role": "head", "shard": nil, "range": nil, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "org-agent"},
			map[string]any{"seat_id": "seat_stage", "role": "stage", "shard": nil, "range": nil, "groups": map[string]any{}, "labels": map[string]any{}, "holder": "orchestrator"},
		}}
}

func agentSeatStreams(t *testing.T, ref map[string]any, grants []runstream.PairGrant, extra map[string]any) *runcontrol.SeatStreams {
	t.Helper()
	listed := []any{}
	for _, grant := range grants {
		listed = append(listed, map[string]any{"type": "pair_grant", "run_id": grant.RunID, "epoch": grant.Epoch, "lane": grant.Lane,
			"from_seat": grant.FromSeat, "to_seat": grant.ToSeat, "carrier": grant.Carrier, "not_after": grant.NotAfter,
			"engine_key_id": grant.EngineKeyID, "signature": grant.Signature})
	}
	message := map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_seat_stage",
		"run_id": crossRun, "seat_id": "seat_stage", "epoch": 1, "grants": listed, "directory": ref}
	for key, value := range extra {
		message[key] = value
	}
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", mustJSON(t, message))
	if err != nil {
		t.Fatal(err)
	}
	return value.(*runcontrol.SeatStreams)
}

func dialRunStreams(t *testing.T, runtime runcontrol.SeatEndpoint, token string) net.Conn {
	t.Helper()
	endpoint, err := url.Parse(runtime.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	pin, _ := hex.DecodeString(runtime.TLSCertificateSHA256)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", endpoint.Host, &tls.Config{
		ServerName: workertls.ServerName(runtime.TLSCertificateSHA256), MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			digest := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(digest[:], pin) != 1 {
				return errors.New("the certificate is not the pinned one")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, strings.TrimRight(runtime.BaseURL, "/")+"/v1/"+runseat.RunStreamsMountPath+"/"+crossRun, nil)
	request.Header = http.Header{"Connection": {"Upgrade"}, "Upgrade": {runstream.SchemaVersion}, "Authorization": {"Bearer " + token}}
	if err := request.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the Worker answered the upgrade HTTP %d", response.StatusCode)
	}
	return &bufferedConn{Conn: conn, reader: reader}
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
