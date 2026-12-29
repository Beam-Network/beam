//go:build unix

package lanes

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
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
)

const (
	tlsRun    = "drun_tls"
	tlsNode   = "node_tls_worker"
	tlsAgent  = "agent_web01"
	tlsOther  = "agent_other"
	tlsEngine = "engine_k"
)

type tlsRig struct {
	lanes      *SeatLanes
	engine     ed25519.PrivateKey
	agentKey   ed25519.PrivateKey
	laneSeed   []byte
	offer      runcontrol.SeatOfferStreams
	directory  runcontrol.RunDirectory
	ref        map[string]any
	grants     map[string][]runcontrol.PairGrant
	tokens     map[string]string
	runtime    runcontrol.SeatEndpoint
	workerSeat *pipelineProgram
}

func newTLSRig(t *testing.T, ctx context.Context, listener bool) *tlsRig {
	t.Helper()
	root, err := os.MkdirTemp("", "bt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	lanes, err := NewSeatLanes(filepath.Join(root, "s"), tlsNode, nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	if listener {
		server := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
		if err := server.Listen(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		lanes.AttachServer(server)
	}
	rig := &tlsRig{lanes: lanes, laneSeed: make([]byte, ed25519.SeedSize), grants: map[string][]runcontrol.PairGrant{},
		tokens: map[string]string{"seat_head": computetest.TLSToken(t), "seat_tail": computetest.TLSToken(t)}}
	_, rig.engine, _ = ed25519.GenerateKey(rand.Reader)
	_, rig.agentKey, _ = ed25519.GenerateKey(rand.Reader)
	_, _ = rand.Read(rig.laneSeed)
	lane := func(from, to string) runcontrol.StreamLane {
		return runcontrol.StreamLane{From: from, To: to, Mode: "frames", Pair: runcontrol.PairRule{All: true}, Choose: runcontrol.StreamChooser{Kind: "fixed"},
			FrameMaxBytes: 4096, WindowFrames: 8, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 256, EverySeconds: 30}}
	}
	rig.offer = runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: tlsEngine, PublicKey: base64.StdEncoding.EncodeToString(rig.engine.Public().(ed25519.PublicKey))},
		Lanes:     map[string]runcontrol.StreamLane{"feed": lane("head", "stage"), "out": lane("stage", "head")},
		Limits:    &runcontrol.StreamLimits{Lanes: 2, Degree: 2}}
	rig.directory = runcontrol.RunDirectory{Schema: runcontrol.RunDirectorySchema, RunID: tlsRun, Epoch: 1, Shards: map[string]int64{}, Seats: []runcontrol.DirectorySeat{
		{SeatID: "seat_head", Role: "head", Groups: map[string]string{}, Holder: "org-agent"},
		{SeatID: "seat_tail", Role: "head", Groups: map[string]string{}, Holder: "org-agent"},
		{SeatID: "seat_stage", Role: "stage", Groups: map[string]string{}, Holder: "orchestrator"},
	}}
	rig.ref = computetest.NewDirectoryServer(t).Put(t, tlsRun, rig.directory)
	deadline := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, name := range []string{"feed", "out"} {
		for _, pair := range runcontrol.LanePairs(rig.directory.LaneDirectory(), rig.rules(), name) {
			signed := runstream.SignGrant(runstream.PairGrant{RunID: tlsRun, Epoch: 1, Lane: name, FromSeat: pair.From, ToSeat: pair.To,
				Carrier: runstream.CarrierWorkerTLS, NotAfter: deadline}, tlsEngine, rig.engine)
			grant := runcontrol.PairGrant{Type: "pair_grant", RunID: tlsRun, Epoch: 1, Lane: name, FromSeat: pair.From, ToSeat: pair.To,
				Carrier: signed.Carrier, NotAfter: signed.NotAfter, EngineKeyID: tlsEngine, Signature: signed.Signature}
			rig.grants[pair.From] = append(rig.grants[pair.From], grant)
			rig.grants[pair.To] = append(rig.grants[pair.To], grant)
		}
	}
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	peers := []runcontrol.SeatLanePeer{
		{SeatID: "seat_head", Host: tlsAgent, PublicKey: base64.StdEncoding.EncodeToString(rig.agentKey.Public().(ed25519.PublicKey)),
			Ticket: runcontrol.ServeTicket{TicketID: "lt-head", SHA256: computetest.TLSDigest(rig.tokens["seat_head"]), ExpiresAt: deadline}},
		{SeatID: "seat_tail", Host: tlsOther, PublicKey: base64.StdEncoding.EncodeToString(otherKey.Public().(ed25519.PublicKey)),
			Ticket: runcontrol.ServeTicket{TicketID: "lt-tail", SHA256: computetest.TLSDigest(rig.tokens["seat_tail"]), ExpiresAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}},
	}
	attempt := "att_stage"
	workspace := runseat.WorkspaceDirectory(lanes.scratch, attempt)
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt, Workspace: workspace,
		Streams: runseat.Streams{SeatOfferStreams: rig.offer, LaneKey: hex.EncodeToString(rig.laneSeed)}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		lanes.DetachLanes(context.Background(), runseat.LaneSeat{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt})
	})
	rig.workerSeat = connectPipelineProgram(t, "seat_stage", workspace)
	if err := lanes.ApplyLanes(ctx, runseat.LaneStreams{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt,
		Streams: rig.seatStreams(t, "seat_stage", map[string]any{"lane_peers": peers})}); err != nil {
		t.Fatal(err)
	}
	mounted, err := lanes.MountLanes(ctx, runseat.LaneSeat{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt})
	if err != nil {
		t.Fatal(err)
	}
	if !listener {
		if mounted.Unavailable == "" || mounted.Runtime != nil {
			t.Fatalf("a Worker without a TLS listener mounted %+v", mounted)
		}
		return rig
	}
	if mounted.Runtime == nil || mounted.Unavailable != "" {
		t.Fatalf("mount %+v", mounted)
	}
	rig.runtime = *mounted.Runtime
	if rig.runtime.Protocol != runcontrol.RunStreamsProtocol || rig.runtime.Host != tlsNode || !strings.HasPrefix(rig.runtime.BaseURL, "https://127.0.0.1:") {
		t.Fatalf("runtime %+v", rig.runtime)
	}

	if _, err := runcontrol.Encode(runcontrol.SeatRuntime{Header: runcontrol.Header{Type: "seat_runtime", SchemaVersion: runcontrol.RunOrchSchemaVersion,
		MessageID: "rt_1"}, RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt, Runtime: rig.runtime}); err != nil {
		t.Fatalf("the runtime does not validate as seat_runtime: %v", err)
	}
	return rig
}

func (rig *tlsRig) rules() map[string]runcontrol.LaneRule {
	rules := map[string]runcontrol.LaneRule{}
	for name, lane := range rig.offer.Lanes {
		rules[name] = runcontrol.LaneRule{From: lane.From, To: lane.To, Pair: lane.Pair}
	}
	return rules
}

func (rig *tlsRig) seatStreams(t *testing.T, seat string, extra map[string]any) runcontrol.SeatStreams {
	t.Helper()
	message := map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_" + seat,
		"run_id": tlsRun, "seat_id": seat, "epoch": 1, "directory": rig.ref, "grants": rig.grants[seat]}
	for key, value := range extra {
		message[key] = value
	}
	encoded, _ := json.Marshal(message)
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
	if err != nil {
		t.Fatal(err)
	}
	return *value.(*runcontrol.SeatStreams)
}

func (rig *tlsRig) dial(header http.Header) (net.Conn, *http.Response, error) {
	endpoint, err := url.Parse(rig.runtime.BaseURL)
	if err != nil {
		return nil, nil, err
	}
	pin, _ := hex.DecodeString(rig.runtime.TLSCertificateSHA256)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", endpoint.Host, &tls.Config{
		ServerName: workertls.ServerName(rig.runtime.TLSCertificateSHA256), MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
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
		return nil, nil, err
	}
	request, _ := http.NewRequest(http.MethodGet, strings.TrimRight(rig.runtime.BaseURL, "/")+"/v1/"+runseat.RunStreamsMountPath+"/"+tlsRun, nil)
	request.Header = header
	if err := request.Write(conn); err != nil {
		conn.Close()
		return nil, nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, response, nil
	}
	return &UpgradedConn{Conn: conn, Reader: reader}, response, nil
}

func upgradeHeader(token string) http.Header {
	header := http.Header{"Connection": {"Upgrade"}, "Upgrade": {runstream.SchemaVersion}}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return header
}

type agentHost struct {
	lanes    *runstream.Lanes
	program  *pipelineProgram
	mu       sync.Mutex
	receipts []runstream.Receipt
}

func (rig *tlsRig) newAgent(t *testing.T) *agentHost {
	t.Helper()
	host := &agentHost{}
	specs := make([]runstream.LaneSpec, 0, len(rig.offer.Lanes))
	for name, lane := range rig.offer.Lanes {
		specs = append(specs, laneSpec(name, lane))
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	laneKey := ed25519.NewKeyFromSeed(rig.laneSeed).Public().(ed25519.PublicKey)
	lanes, err := runstream.NewLanes(runstream.LanesConfig{
		Host: runstream.HostConfig{RunID: tlsRun, HostID: tlsAgent, Tick: 10 * time.Millisecond,
			Keys: runstream.StaticKeys{Private: map[string]ed25519.PrivateKey{"seat_head": rig.agentKey},
				Public: map[string]ed25519.PublicKey{"seat_head": rig.agentKey.Public().(ed25519.PublicKey), "seat_stage": laneKey},
				Engine: map[string]ed25519.PublicKey{tlsEngine: rig.engine.Public().(ed25519.PublicKey)}},
			Events: func(event runstream.Event) {
				if event.Kind == runstream.EventReceipt && event.Receipt != nil {
					host.mu.Lock()
					host.receipts = append(host.receipts, *event.Receipt)
					host.mu.Unlock()
				}
			}},
		Lanes: specs,

		HostOf: func(seat string) (string, bool) {
			if seat == "seat_stage" {
				return rig.runtime.Host, true
			}
			return tlsAgent, seat == "seat_head"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lanes.Close)
	host.lanes = lanes
	workspace := t.TempDir()
	if _, err := lanes.AttachSeat("seat_head", workspace); err != nil {
		t.Fatal(err)
	}
	host.program = connectPipelineProgram(t, "seat_head", workspace)
	streams := rig.seatStreams(t, "seat_head", map[string]any{"lane_tickets": []runcontrol.SeatLaneTicket{{SeatID: "seat_stage", AttemptID: "att_stage",
		Ticket: runcontrol.LaneTicketGrant{TicketID: "lt-head", Token: rig.tokens["seat_head"], ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}}})
	document := computetest.DirectoryJCS(t, rig.directory)
	seats := make([]runstream.DirectorySeat, 0, len(rig.directory.Seats))
	for _, seat := range rig.directory.Seats {
		seats = append(seats, runstream.DirectorySeat{SeatID: seat.SeatID, Role: seat.Role, Groups: map[string]string{}})
	}
	var pairs []runstream.LanePair
	for _, name := range []string{"feed", "out"} {
		for _, pair := range runcontrol.LanePairs(rig.directory.LaneDirectory(), rig.rules(), name) {
			pairs = append(pairs, runstream.LanePair{Lane: name, From: pair.From, To: pair.To})
		}
	}
	grants := make([]runstream.PairGrant, 0, len(streams.Grants))
	for _, grant := range streams.Grants {
		grants = append(grants, runstream.PairGrant{Type: grant.Type, RunID: grant.RunID, Epoch: uint64(grant.Epoch), Lane: grant.Lane, FromSeat: grant.FromSeat,
			ToSeat: grant.ToSeat, Carrier: grant.Carrier, NotAfter: grant.NotAfter, EngineKeyID: grant.EngineKeyID, Signature: grant.Signature})
	}
	if err := lanes.Apply("seat_head", runstream.Directory{Epoch: 1, Seats: seats, Pairs: pairs, Document: document}, grants); err != nil {
		t.Fatal(err)
	}
	return host
}

func expectFrame(t *testing.T, program *pipelineProgram, lane, from string) map[string]any {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case record, open := <-program.records:
			if !open {
				t.Fatalf("%s: the socket closed", program.seat)
			}
			if record["type"] == runstream.SocketFrameType && record["lane"] == lane && record["from"] == from {
				return record
			}
		case <-timeout:
			t.Fatalf("%s: no %s frame from %s", program.seat, lane, from)
		}
	}
}

func sendFrame(t *testing.T, program *pipelineProgram, lane string, key uint64, payload []byte) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var events []map[string]any
		answer, err := program.send(lane, key, payload, &events, deadline)
		if err != nil {
			t.Fatal(err)
		}
		if answer["type"] == runstream.SocketSentType {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: %s stayed blocked", program.seat, lane)
}

func TestWorkerTLSLinkCarriesAgentPairsBothWays(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig := newTLSRig(t, ctx, true)

	for _, refused := range []struct {
		name   string
		header http.Header
		status int
	}{
		{"no upgrade", http.Header{"Authorization": {"Bearer " + rig.tokens["seat_head"]}}, http.StatusUpgradeRequired},
		{"no ticket", upgradeHeader(""), http.StatusUnauthorized},
		{"an expired ticket", upgradeHeader(rig.tokens["seat_tail"]), http.StatusUnauthorized},
		{"a token of no pair", upgradeHeader(computetest.TLSToken(t)), http.StatusUnauthorized},
	} {
		conn, response, err := rig.dial(refused.header)
		if err != nil {
			t.Fatalf("%s: %v", refused.name, err)
		}
		if conn != nil {
			conn.Close()
			t.Fatalf("%s: the Worker upgraded the link", refused.name)
		}
		if response.StatusCode != refused.status {
			t.Fatalf("%s: HTTP %d, want %d", refused.name, response.StatusCode, refused.status)
		}
		var body struct{ Code string }
		_ = json.NewDecoder(response.Body).Decode(&body)
		if refused.status == http.StatusUnauthorized && body.Code != "lane_forbidden" {
			t.Fatalf("%s: code %q", refused.name, body.Code)
		}
	}

	agent := rig.newAgent(t)
	conn, response, err := rig.dial(upgradeHeader(rig.tokens["seat_head"]))
	if err != nil || conn == nil {
		t.Fatalf("the link: %v %+v", err, response)
	}
	if err := agent.lanes.Attach(rig.runtime.Host, runstream.CarrierWorkerTLS, conn); err != nil {
		t.Fatal(err)
	}
	for _, program := range []*pipelineProgram{agent.program, rig.workerSeat} {
		if err := program.write(runstream.SocketRead{Type: runstream.SocketReadType, Frames: runstream.SocketMaxReadFrames}, nil); err != nil {
			t.Fatal(err)
		}
	}
	sendFrame(t, agent.program, "feed", 1, []byte("activations for the stage"))
	frame := expectFrame(t, rig.workerSeat, "feed", "seat_head")
	if frame["payload_bytes"] != len("activations for the stage") {
		t.Fatalf("the stage read %+v", frame)
	}
	sendFrame(t, rig.workerSeat, "out", 2, []byte("tokens for the head"))
	if frame := expectFrame(t, agent.program, "out", "seat_stage"); frame["payload_bytes"] != len("tokens for the head") {
		t.Fatalf("the head read %+v", frame)
	}

	agent.lanes.Flush("seat_head")
	state, err := rig.lanes.LaneState(ctx, runseat.LaneSeat{RunID: tlsRun, SeatID: "seat_stage", AttemptID: "att_stage", Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	settle, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	if err := agent.lanes.Settle(settle, "seat_head"); err != nil {
		t.Fatal(err)
	}
	agentPublic := rig.agentKey.Public().(ed25519.PublicKey)
	lanePublic := ed25519.NewKeyFromSeed(rig.laneSeed).Public().(ed25519.PublicKey)
	keyOf := map[string]ed25519.PublicKey{"seat_head": agentPublic, "seat_stage": lanePublic}
	check := func(side string, receipts []runstream.Receipt) {
		lanes := map[string]bool{}
		for _, receipt := range receipts {
			sender, receiver := runstream.VerifyReceipt(tlsRun, receipt, keyOf[receipt.FromSeat], keyOf[receipt.ToSeat])
			if !sender || !receiver || receipt.Frames != 1 {
				t.Fatalf("%s: receipt %+v: sender %v, receiver %v", side, receipt, sender, receiver)
			}
			lanes[receipt.Lane] = true
		}
		if !lanes["feed"] || !lanes["out"] {
			t.Fatalf("%s: receipts of %v, want feed and out", side, lanes)
		}
	}
	workerReceipts := make([]runstream.Receipt, 0, len(state.Receipts))
	for _, booked := range state.Receipts {
		workerReceipts = append(workerReceipts, booked.Receipt)
	}
	check("the Worker", workerReceipts)
	agent.mu.Lock()
	check("the agent", append([]runstream.Receipt(nil), agent.receipts...))
	agent.mu.Unlock()

	raw, _, err := rig.dial(upgradeHeader(rig.tokens["seat_head"]))
	if err != nil || raw == nil {
		t.Fatalf("a second link: %v", err)
	}
	defer raw.Close()
	_ = raw.SetReadDeadline(time.Now().Add(10 * time.Second))
	hello, _ := runstream.EncodeControl(&runstream.Hello{Type: runstream.TypeHello, SchemaVersion: runstream.SchemaVersion, RunID: tlsRun,
		FromHost: tlsAgent, ToHost: tlsNode, Carrier: runstream.CarrierWorkerTLS, Nonce: hex.EncodeToString(make([]byte, 16)), Grants: []runstream.PairGrant{}})
	writeRecord(t, raw, runstream.RecordControl, hello)
	reader := bufio.NewReader(raw)
	if message, err := readControl(reader); err != nil {
		t.Fatalf("no hello: %v", err)
	} else if _, ok := message.(*runstream.Hello); !ok {
		t.Fatalf("answered %T, not a hello", message)
	}
	opened, _ := runstream.EncodeControl(&runstream.Open{Type: runstream.TypeOpen, Lane: "feed", FromSeat: "seat_tail", ToSeat: "seat_stage", Epoch: 1,
		StreamID: hex.EncodeToString([]byte("0123456789abcdef"))})
	writeRecord(t, raw, runstream.RecordControl, opened)
	for {
		message, err := readControl(reader)
		if err != nil {
			t.Fatalf("the open was not refused: %v", err)
		}
		if closed, ok := message.(*runstream.Close); ok && closed.FromSeat == "seat_tail" {
			if closed.Reason != runstream.CloseGrantRefused {
				t.Fatalf("close %+v", closed)
			}
			return
		}
	}
}

func TestWorkerTLSPairNeedsTheListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newTLSRig(t, ctx, false)
}

func TestWorkerTLSMountOnlyForWorkerTLSPairs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig := newTLSRig(t, ctx, true)

	lanes, err := NewSeatLanes(t.TempDir(), tlsNode, nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	attempt := "att_alone"
	workspace := runseat.WorkspaceDirectory(lanes.scratch, attempt)
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lanes.AttachLanes(ctx, runseat.LaneAttach{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt, Workspace: workspace,
		Streams: runseat.Streams{SeatOfferStreams: rig.offer, LaneKey: hex.EncodeToString(rig.laneSeed)}}); err != nil {
		t.Fatal(err)
	}
	defer lanes.DetachLanes(ctx, runseat.LaneSeat{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt})
	mounted, err := lanes.MountLanes(ctx, runseat.LaneSeat{RunID: tlsRun, SeatID: "seat_stage", AttemptID: attempt})
	if err != nil || mounted.Runtime != nil || mounted.Unavailable != "" {
		t.Fatalf("mount without a worker-tls pair: %+v %v", mounted, err)
	}
}
