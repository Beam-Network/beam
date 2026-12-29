//go:build unix

package seat

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

const (
	fakePredictEnv     = "BEAM_ACTION_FAKE_PREDICT"
	fakePredictExitEnv = "BEAM_ACTION_FAKE_PREDICT_EXIT"
	fakeBinaryEnv      = "BEAM_ACTION_TEST_BINARY"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakePredictEnv) == "1" {
		fakePredictProgram()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakePredictProgram() {
	reader := bufio.NewReader(os.Stdin)
	write := func(value any) {
		data, _ := json.Marshal(value)
		_, _ = os.Stdout.Write(append(data, '\n'))
	}
	var seat net.Conn
	defer func() {
		if seat != nil {
			_ = seat.Close()
		}
	}()
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var message map[string]any
		_ = json.Unmarshal(line, &message)
		switch message["type"] {
		case "load":
			options, _ := message["options"].(map[string]any)
			record := map[string]any{"options": options}
			if split, ok := options["split"].(map[string]any); ok {
				seat, record["seat"] = joinSeatSocket(split)
			}
			data, _ := json.Marshal(record)
			_ = os.WriteFile("load.json", data, 0o600)
			write(map[string]any{"type": "ready", "operations": []string{"describe"}})
			if os.Getenv(fakePredictExitEnv) == "1" {
				time.Sleep(100 * time.Millisecond)
				os.Exit(3)
			}
		case "shutdown":
			return
		}
	}
}

func joinSeatSocket(split map[string]any) (net.Conn, map[string]any) {
	conn, err := net.DialTimeout("unix", modelserve.SeatSocketPath, 5*time.Second)
	if err != nil {
		return nil, map[string]any{"error": err.Error()}
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	header, err := readSeatRecord(conn)
	if err != nil {
		return conn, map[string]any{"error": err.Error()}
	}
	result := map[string]any{"first": header["type"], "path": header["path"]}
	path, _ := header["path"].(string)
	data, err := os.ReadFile(path)
	if err != nil {
		result["error"] = err.Error()
		return conn, result
	}
	var directory struct {
		Seats []struct {
			SeatID string `json:"seat_id"`
			Range  []int  `json:"range"`
		} `json:"seats"`
	}
	_ = json.Unmarshal(data, &directory)
	for _, entry := range directory.Seats {
		if entry.SeatID == split["seatId"] {
			result["range"] = entry.Range
		}
	}
	return conn, result
}

func readSeatRecord(conn net.Conn) (map[string]any, error) {
	var length [4]byte
	if _, err := io.ReadFull(conn, length[:]); err != nil {
		return nil, err
	}
	header := make([]byte, binary.BigEndian.Uint32(length[:]))
	if _, err := io.ReadFull(conn, header); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(conn, length[:]); err != nil {
		return nil, err
	}
	if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(length[:]))); err != nil {
		return nil, err
	}
	var decoded map[string]any
	return decoded, json.Unmarshal(header, &decoded)
}

func fakeServeEngine(t *testing.T) string {
	t.Helper()
	t.Setenv(fakeBinaryEnv, os.Args[0])
	script := filepath.Join(t.TempDir(), "engine")
	body := `#!/bin/sh
case "$1" in run) ;; *) exit 0 ;; esac
work=""
for arg in "$@"; do
	case "$arg" in
	--mount=type=bind,src=*,dst=/workspace) work="${arg#--mount=type=bind,src=}"; work="${work%,dst=/workspace}" ;;
	esac
done
cd "$work" || exit 1
` + fakePredictEnv + `=1 exec "$` + fakeBinaryEnv + `" -test.run='^$'
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script
}

type recordingMounts struct {
	mu     sync.Mutex
	mounts []runseat.ServeMount
}

func (m *recordingMounts) MountServe(_ context.Context, mount runseat.ServeMount) (runseat.ServeMountReply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mounts = append(m.mounts, mount)
	return runseat.ServeMountReply{BaseURL: "https://worker.invalid", TLSCertificateSHA256: strings.Repeat("c", 64), ExpiresAt: mount.ExpiresAt}, nil
}

func (m *recordingMounts) UnmountServe(context.Context, string, string) error { return nil }

func (m *recordingMounts) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.mounts)
}

var serveTestPredict = `{"schema":"beam-predict/v2","formats":[{"id":"weights","match":{"files":["*.bin"]}}],` +
	`"operations":{"describe":{"mode":"call","input":{"type":"object"},"output":{"type":"object"}}},` +
	`"split":{"modes":["whole","slice","head"],"lanes":{"feed":{"frameBytes":1048576},"fwd":{"frameBytes":1048576},"out":{"frameBytes":1048576}}},` +
	`"runtimes":{"container":{"image":"ghcr.io/example-org/predict-fake@sha256:` + strings.Repeat("b", 64) + `",` +
	`"command":["python3","/action/main.py"],"platforms":["linux/amd64","linux/arm64"]}}}`

type serveTestSeat struct {
	serve  *seatServe
	host   *seatHost
	mounts *recordingMounts
	ticket string
	engine ed25519.PrivateKey
}

func newServeTestSeat(t *testing.T, shard *runcontrol.OfferShard, withLanes bool) *serveTestSeat {
	t.Helper()
	scratch := computetest.ShortScratch(t)
	action, _ := json.Marshal(map[string]any{"name": "@beam/predict-fake", "version": "0.1.0",
		"catalog": map[string]any{"predict": json.RawMessage(serveTestPredict)}})
	archive := packServeProgram(t, t.TempDir(), action)
	archiveSum := sha256.Sum256(archive)
	digest := hex.EncodeToString(archiveSum[:])
	cacheRoot := filepath.Join(scratch, "cache")
	if err := os.MkdirAll(filepath.Join(cacheRoot, "sha256", digest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheRoot, "sha256", digest, "artifact"), archive, 0o600); err != nil {
		t.Fatal(err)
	}
	weights := []byte("weights")
	revision := strings.Repeat("e", 40)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/org/model/resolve/"+revision+"/model.bin" {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "model.bin", time.Time{}, bytes.NewReader(weights))
	}))
	t.Cleanup(hub.Close)
	t.Setenv(modelserve.EnvHFEndpoint, hub.URL)
	weightsSum := sha256.Sum256(weights)
	canonical, err := runcontrol.JCS([]byte(serveTestPredict))
	if err != nil {
		t.Fatal(err)
	}
	predictSum := sha256.Sum256(canonical)
	ticket := "ticket-serve-slice"
	ticketSum := sha256.Sum256([]byte(ticket))
	serve := runseat.Serve{Slot: "serve", PredictSHA256: hex.EncodeToString(predictSum[:]), Options: json.RawMessage(`{"temperature":0}`),
		Model: runcontrol.ServedModel{Source: "huggingface", Repo: "org/model", Revision: revision, Format: "weights",
			Files: []runcontrol.ServedModelFile{{Path: "model.bin", SizeBytes: int64(len(weights)), SHA256: hex.EncodeToString(weightsSum[:])}}},
		Ticket: runcontrol.ServeTicket{TicketID: "stk_slice", SHA256: hex.EncodeToString(ticketSum[:]),
			ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)},
		Shard: shard}
	slot := "serve"
	seat := runseat.Seat{RunID: "drun_slice", SeatID: "seat_1", AttemptID: "att_slice_1", Role: "stage", Lifetime: "session",
		MemoryBytes: 256 << 20, Permissions: []string{}, Install: []runcontrol.Install{}, Serve: &serve,
		Session: &runcontrol.SeatSession{Protocol: runcontrol.MemberRunProtocol, Features: []string{},
			Steps: []runcontrol.SessionStep{{Phase: "round", StepID: "serve", Slot: &slot, Duty: "compute"}}},
		Slots: []runseat.SlotAction{{Slot: "serve", Package: "@beam/predict-fake", Version: "0.1.0", ArtifactSHA256: "sha256:" + digest,
			RegistryArtifact: contracts.ActionRegistryArtifact{URL: "https://registry.example/predict-fake"},
			Sandbox:          contracts.ActionSandbox{Runtime: computehost.SandboxOCI, OCIImage: "ghcr.io/example-org/predict-fake@sha256:" + strings.Repeat("b", 64)}}}}
	fixture := &serveTestSeat{mounts: &recordingMounts{}, ticket: ticket}
	host := &seatHost{actions: &computehost.Handler{Config: computehost.Config{ScratchRoot: scratch, CacheRoot: cacheRoot, OCIBinary: fakeServeEngine(t)}},
		spec:      domain.Spec{Resources: domain.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20}},
		directory: runseat.SeatDirectory(scratch, seat.AttemptID), workspace: runseat.WorkspaceDirectory(scratch, seat.AttemptID),
		inbox: runseat.InboxDirectory(scratch, seat.AttemptID), done: make(chan struct{})}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if withLanes {
		lanes, err := lanes.NewSeatLanes(scratch, "node_slice_test", nil, loopbackDirectories())
		if err != nil {
			t.Fatal(err)
		}
		var streams runseat.Streams
		streams, fixture.engine = sliceStreams(t)
		seat.Session.Features = []string{runcontrol.FeatureSeatSocket}
		seat.Streams = &streams
		host.lanes = lanes
	}
	host.seat = seat
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	fixture.host = host
	fixture.serve = &seatServe{host: host, serve: serve, mounter: fixture.mounts}
	t.Cleanup(fixture.serve.close)
	return fixture
}

func sliceStreams(t *testing.T) (runseat.Streams, ed25519.PrivateKey) {
	t.Helper()
	_, engine, _ := ed25519.GenerateKey(rand.Reader)
	seed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(seed)
	return runseat.Streams{SeatOfferStreams: runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(engine.Public().(ed25519.PublicKey))},
		Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next"},
			Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 1024, WindowFrames: 2, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 16, EverySeconds: 30}}},
		Limits: &runcontrol.StreamLimits{Lanes: 1, Degree: 2}}, LaneKey: hex.EncodeToString(seed)}, engine
}

func (f *serveTestSeat) seatStreams(t *testing.T) runseat.Message {
	t.Helper()
	seat := func(id string, shard, from, to int) map[string]any {
		return map[string]any{"seat_id": id, "role": "stage", "shard": shard, "range": []int{from, to}, "groups": map[string]any{},
			"labels": map[string]any{}, "holder": "orchestrator"}
	}
	directory := computetest.NewDirectoryServer(t).Put(t, "drun_slice", map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": "drun_slice",
		"epoch": 1, "shards": map[string]any{"stage": 3}, "seats": []any{seat("seat_0", 0, 0, 4), seat("seat_1", 1, 4, 8), seat("seat_2", 2, 8, 12)}})
	grant := runstream.SignGrant(runstream.PairGrant{RunID: "drun_slice", Epoch: 1, Lane: "fwd", FromSeat: "seat_0", ToSeat: "seat_1",
		Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", f.engine)
	encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion, "message_id": "msg_1",
		"run_id": "drun_slice", "seat_id": "seat_1", "epoch": 1, "directory": directory, "grants": []any{map[string]any{"type": "pair_grant",
			"run_id": "drun_slice", "epoch": 1, "lane": "fwd", "from_seat": "seat_0", "to_seat": "seat_1", "carrier": "circuit",
			"not_after": grant.NotAfter, "engine_key_id": "engine_k", "signature": grant.Signature}}})
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
	if err != nil {
		t.Fatal(err)
	}
	return runseat.Message{Type: runseat.MessageSeatStreams, SeatStreams: value.(*runcontrol.SeatStreams)}
}

func (f *serveTestSeat) events() []runseat.Event {
	f.host.mu.Lock()
	defer f.host.mu.Unlock()
	return append([]runseat.Event(nil), f.host.state.Events...)
}

func (f *serveTestSeat) event(kind string) *runseat.Event {
	for _, event := range f.events() {
		if event.Kind == kind {
			return &event
		}
	}
	return nil
}

func awaitLoad(t *testing.T, folder string) (string, map[string]any) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		found := ""
		_ = filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Name() == "load.json" {
				found = path
				return fs.SkipAll
			}
			return nil
		})
		if found != "" {
			if data, err := os.ReadFile(found); err == nil {
				var record map[string]any
				if json.Unmarshal(data, &record) == nil {
					return found, record
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no program loaded under %s", folder)
	return "", nil
}

func awaitEnd(t *testing.T, host *seatHost) error {
	t.Helper()
	select {
	case <-host.done:
		return host.endErr
	case <-time.After(20 * time.Second):
		t.Fatal("the seat did not end")
		return nil
	}
}

func TestServeSliceStartsItsProgramOnItsSeatSocket(t *testing.T) {
	f := newServeTestSeat(t, &runcontrol.OfferShard{Shard: 1, Range: [2]int64{4, 8}, Bytes: 64 << 20}, true)
	ctx := context.Background()
	if failure := f.serve.start(ctx); failure != nil {
		t.Fatalf("seat start: %v", failure)
	}
	if f.event(runseat.EventReady) == nil {
		t.Fatal("the slice is not ready")
	}
	if f.event(runseat.EventRuntime) != nil || f.mounts.count() != 0 || f.serve.socket != "" {
		t.Fatalf("a slice mounted a serve endpoint: %d mounts, %+v", f.mounts.count(), f.event(runseat.EventRuntime))
	}
	socket := runseat.LaneSocketPath(f.host.workspace)
	if _, err := os.Stat(socket); err != nil {
		t.Fatalf("the slice's seat socket does not listen: %v", err)
	}

	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(f.host.workspace, "load.json")); err == nil {
		t.Fatal("the slice's program started before its directory")
	}

	f.serve.handle(ctx, f.seatStreams(t))
	path, record := awaitLoad(t, f.host.workspace)
	if filepath.Dir(path) != f.host.workspace {
		t.Fatalf("the slice's program works in %s, not its seat's workspace", filepath.Dir(path))
	}
	options, _ := record["options"].(map[string]any)
	split, _ := json.Marshal(options["split"])
	if string(split) != `{"mode":"slice","seatId":"seat_1"}` || options["temperature"] != float64(0) {
		t.Fatalf("load options = %v", options)
	}
	joined, _ := json.Marshal(record["seat"])
	if string(joined) != `{"first":"directory","path":"directory/1.json","range":[4,8]}` {
		t.Fatalf("the program's seat socket gave %s", joined)
	}

	f.serve.handle(ctx, f.seatStreams(t))
	if state, detail := serviceState(f.serve.manager.Status(f.serve.slice.ServiceID), f.serve.slice.ServiceID); state != "ready" {
		t.Fatalf("the slice's service is %s: %s", state, detail)
	}

	f.serve.stop(ctx, runcontrol.SeatStop{})
	if err := awaitEnd(t, f.host); err != nil {
		t.Fatalf("a stopped slice ended %v", err)
	}
	if left := f.event(runseat.EventLeft); left != nil {
		t.Fatalf("a stopped slice left %+v", left.Left)
	}
	if _, err := os.Stat(socket); err == nil {
		t.Fatal("the seat socket outlives the slice")
	}
	if _, err := os.Stat(filepath.Join(f.host.workspace, "model")); err == nil {
		t.Fatal("the program's folders outlive the slice")
	}
}

func TestServeSliceLoadsWithItsKVBudget(t *testing.T) {

	f := newServeTestSeat(t, &runcontrol.OfferShard{Shard: 1, Range: [2]int64{4, 8}, Bytes: 64 << 20, KVBytes: 4 * 512 * 12288}, true)
	ctx := context.Background()
	if failure := f.serve.start(ctx); failure != nil {
		t.Fatalf("seat start: %v", failure)
	}
	f.serve.handle(ctx, f.seatStreams(t))
	_, record := awaitLoad(t, f.host.workspace)
	options, _ := record["options"].(map[string]any)
	split, _ := json.Marshal(options["split"])
	if string(split) != `{"kvBudgetMiB":24,"mode":"slice","seatId":"seat_1"}` || options["temperature"] != float64(0) {
		t.Fatalf("load options = %v", options)
	}
	if logged := sliceKVBudget(f.serve.serve.Shard); logged != "KV budget 24 MiB (kv_bytes 25165824)" {
		t.Fatalf("the slice logs %q", logged)
	}
	f.serve.stop(ctx, runcontrol.SeatStop{})
	if err := awaitEnd(t, f.host); err != nil {
		t.Fatalf("a stopped slice ended %v", err)
	}
}

func TestServeSliceWhoseProgramEndsLeavesFailed(t *testing.T) {
	t.Setenv(fakePredictExitEnv, "1")
	f := newServeTestSeat(t, &runcontrol.OfferShard{Shard: 1, Range: [2]int64{4, 8}, Bytes: 64 << 20}, true)
	ctx := context.Background()
	if failure := f.serve.start(ctx); failure != nil {
		t.Fatalf("seat start: %v", failure)
	}
	f.serve.handle(ctx, f.seatStreams(t))
	if err := awaitEnd(t, f.host); err == nil {
		t.Fatal("the slice ended without an error")
	}
	left := f.event(runseat.EventLeft)
	if left == nil || left.Left.Reason != "failed" || left.Left.Failure == nil || left.Left.Failure.Code != "action_exit_nonzero" {
		t.Fatalf("the slice left %+v", left)
	}
}

func TestServeWholeModelSeatIsUnchanged(t *testing.T) {
	for name, shard := range map[string]*runcontrol.OfferShard{
		"unsharded":               nil,
		"one shard without lanes": {Shard: 0, Range: [2]int64{0, 12}, Bytes: 64 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			f := newServeTestSeat(t, shard, false)
			ctx := context.Background()
			if failure := f.serve.start(ctx); failure != nil {
				t.Fatalf("seat start: %v", failure)
			}
			runtime := f.event(runseat.EventRuntime)
			if f.mounts.count() != 1 || runtime == nil || runtime.Runtime.Protocol != runcontrol.ServeSessionsProtocol || f.event(runseat.EventReady) == nil {
				t.Fatalf("the seat's endpoint: %d mounts, runtime %+v", f.mounts.count(), runtime)
			}
			if _, err := os.Stat(runseat.LaneSocketPath(f.host.workspace)); err == nil {
				t.Fatal("a whole-model seat holds a seat socket")
			}
			client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", f.serve.socket)
			}}}
			body, _ := json.Marshal(map[string]any{"serviceId": "msvc_wholemodel1", "predict": json.RawMessage(serveTestPredict)})
			request, _ := http.NewRequest(http.MethodPost, "http://seat/ops/"+modelserve.OperationStart, bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer "+f.ticket)
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			answer, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if !strings.Contains(string(answer), `"type":"result"`) {
				t.Fatalf("serve.start answered %s", answer)
			}
			path, record := awaitLoad(t, f.host.directory)
			if strings.HasPrefix(path, f.host.workspace) {
				t.Fatalf("a whole model works in the seat's workspace: %s", path)
			}
			options, _ := record["options"].(map[string]any)
			if len(options) != 1 || options["temperature"] != float64(0) || record["seat"] != nil {
				t.Fatalf("whole-model load: %v", record)
			}
		})
	}
}

func TestServeSeatSocketNeedsItsShard(t *testing.T) {
	scratch := t.TempDir()
	laneHost, err := lanes.NewSeatLanes(scratch, "node_slice_admission", nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewSeatHandler(SeatConfig{Config: computehost.Config{ScratchRoot: scratch, RegistryHosts: []string{"registry.example"}, AllowedPermissions: []string{"*"}},
		ServeMounts: func() serve.ServeMounter { return &recordingMounts{} }, Lanes: func() lanes.LaneHost { return laneHost }})
	if err != nil {
		t.Fatal(err)
	}
	f := newServeTestSeat(t, &runcontrol.OfferShard{Shard: 1, Range: [2]int64{4, 8}, Bytes: 1}, true)
	validate := func(seat runseat.Seat) error {
		payload, _ := json.Marshal(seat)
		return h.Validate(domain.Spec{Kind: domain.KindRunSeat, Payload: payload})
	}
	slice := f.host.seat
	if err := validate(slice); err != nil {
		t.Fatalf("a slice is refused: %v", err)
	}
	unsharded := slice
	serve := *slice.Serve
	serve.Shard = nil
	unsharded.Serve = &serve
	if err := validate(unsharded); err == nil || !strings.Contains(err.Error(), "only as a slice") {
		t.Fatalf("a serve seat socket without its shard: %v", err)
	}

	overKV := slice
	overServe := *slice.Serve
	overShard := *overServe.Shard
	overShard.KVBytes = overShard.Bytes + 1
	overServe.Shard = &overShard
	overKV.Serve = &overServe
	if err := validate(overKV); err == nil || !strings.Contains(err.Error(), "KV bytes") {
		t.Fatalf("a slice whose KV bytes pass its bytes: %v", err)
	}
	whole := newServeTestSeat(t, &runcontrol.OfferShard{Shard: 0, Range: [2]int64{0, 12}, Bytes: 1}, false).host.seat
	if err := validate(whole); err != nil {
		t.Fatalf("a one-shard serve seat without lanes is refused: %v", err)
	}
	if !sliceSeat(slice) || sliceSeat(whole) || sliceSeat(unsharded) {
		t.Fatal("sliceSeat")
	}
}
