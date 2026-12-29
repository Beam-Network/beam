//go:build unix

package lanes

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/runstream"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/computetest"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const wideRun = "drun_wide"

type wideRig struct {
	lanes     *SeatLanes
	server    *computetest.DirectoryServer
	engine    ed25519.PrivateKey
	streams   runseat.Streams
	pipelines int
	stages    int
}

func newWideRig(t *testing.T, pipelines, stages int, seats ...string) *wideRig {
	t.Helper()
	root, err := os.MkdirTemp("", "bw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	lanes, err := NewSeatLanes(root, "node_wide_test", nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	rig := &wideRig{lanes: lanes, server: computetest.NewDirectoryServer(t), pipelines: pipelines, stages: stages}
	_, rig.engine, _ = ed25519.GenerateKey(rand.Reader)
	seed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(seed)
	rig.streams = runseat.Streams{SeatOfferStreams: runcontrol.SeatOfferStreams{
		EngineKey: runcontrol.OfferEngineKey{KeyID: "engine_k", PublicKey: base64.StdEncoding.EncodeToString(rig.engine.Public().(ed25519.PublicKey))},
		Lanes: map[string]runcontrol.StreamLane{"fwd": {From: "stage", To: "stage", Mode: "frames", Pair: runcontrol.PairRule{Shard: "next", Within: "pipe"},
			Choose: runcontrol.StreamChooser{Kind: "fixed"}, FrameMaxBytes: 1024, WindowFrames: 2, ResumeSeconds: 10, Class: "latency", Relay: "refused",
			Receipts: runcontrol.StreamReceiptsEvery{EveryFrames: 16, EverySeconds: 30}}},
		Groups: map[string]runcontrol.StreamGroup{"pipe": {Role: "stage"}}}, LaneKey: hex.EncodeToString(seed)}
	for _, seat := range seats {
		workspace := runseat.WorkspaceDirectory(lanes.scratch, "att_"+seat)
		if err := os.MkdirAll(workspace, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := lanes.AttachLanes(context.Background(), runseat.LaneAttach{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat,
			Workspace: workspace, Streams: rig.streams}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = lanes.DetachLanes(context.Background(), runseat.LaneSeat{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat})
		})
	}
	return rig
}

func wideSeat(pipeline, stage int) string { return fmt.Sprintf("seat_p%03d_s%03d", pipeline, stage) }

func (rig *wideRig) directory(epoch int) map[string]any {
	seats := make([]any, 0, rig.pipelines*rig.stages)
	for pipeline := range rig.pipelines {
		for stage := range rig.stages {
			seats = append(seats, map[string]any{"seat_id": wideSeat(pipeline, stage), "role": "stage", "shard": stage, "range": []int{stage, stage + 1},
				"groups": map[string]any{"pipe": strconv.Itoa(pipeline)}, "labels": map[string]any{}, "holder": "orchestrator"})
		}
	}
	return map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": wideRun, "epoch": epoch, "shards": map[string]any{"stage": rig.stages},
		"seats": seats}
}

func (rig *wideRig) seatStreams(t *testing.T, seat string, epoch int, ref map[string]any) runcontrol.SeatStreams {
	t.Helper()
	var pipeline, stage int
	if _, err := fmt.Sscanf(seat, "seat_p%03d_s%03d", &pipeline, &stage); err != nil {
		t.Fatal(err)
	}
	var pairs [][2]string
	if stage > 0 {
		pairs = append(pairs, [2]string{wideSeat(pipeline, stage-1), seat})
	}
	if stage < rig.stages-1 {
		pairs = append(pairs, [2]string{seat, wideSeat(pipeline, stage+1)})
	}
	grants := []any{}
	for _, pair := range pairs {
		grant := runstream.SignGrant(runstream.PairGrant{RunID: wideRun, Epoch: uint64(epoch), Lane: "fwd", FromSeat: pair[0], ToSeat: pair[1],
			Carrier: runstream.CarrierCircuit, NotAfter: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, "engine_k", rig.engine)
		grants = append(grants, map[string]any{"type": "pair_grant", "run_id": wideRun, "epoch": epoch, "lane": "fwd", "from_seat": pair[0],
			"to_seat": pair[1], "carrier": "circuit", "not_after": grant.NotAfter, "engine_key_id": "engine_k", "signature": grant.Signature})
	}
	encoded, _ := json.Marshal(map[string]any{"type": "seat_streams", "schema_version": runcontrol.MemberHostSchemaVersion,
		"message_id": "msg_" + seat + "_" + strconv.Itoa(epoch), "run_id": wideRun, "seat_id": seat, "epoch": epoch, "directory": ref, "grants": grants})
	value, err := runcontrol.ValidateJSON(runcontrol.MemberHostSchemaVersion, "seat_streams", "engine", encoded)
	if err != nil {
		t.Fatal(err)
	}
	return *value.(*runcontrol.SeatStreams)
}

func (rig *wideRig) apply(seat string, streams runcontrol.SeatStreams) error {
	return rig.lanes.ApplyLanes(context.Background(), runseat.LaneStreams{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat, Streams: streams})
}

func (rig *wideRig) staged(seat string, epoch int) []byte {
	data, err := os.ReadFile(filepath.Join(runseat.WorkspaceDirectory(rig.lanes.scratch, "att_"+seat), "directory", strconv.Itoa(epoch)+".json"))
	if err != nil {
		return nil
	}
	return data
}

func TestSeatLanesFetchWideDirectoryOnce(t *testing.T) {
	for _, size := range []struct{ pipelines, stages int }{{3, 100}, {100, 100}} {
		seats := size.pipelines * size.stages
		t.Run(fmt.Sprintf("%d seats", seats), func(t *testing.T) {
			logs := captureLog(t)
			first, second := wideSeat(1, 4), wideSeat(1, 5)
			rig := newWideRig(t, size.pipelines, size.stages, first, second)
			ref := rig.server.Put(t, wideRun, rig.directory(1))
			messages := map[string]runcontrol.SeatStreams{first: rig.seatStreams(t, first, 1, ref), second: rig.seatStreams(t, second, 1, ref)}
			var wait sync.WaitGroup
			failures := make(chan error, 2)
			for seat, message := range messages {
				wait.Add(1)
				go func() {
					defer wait.Done()
					if err := rig.apply(seat, message); err != nil {
						failures <- fmt.Errorf("%s: %w", seat, err)
					}
				}()
			}
			wait.Wait()
			close(failures)
			for err := range failures {
				t.Fatal(err)
			}
			if requests := rig.server.Requests(ref); requests != 1 {
				t.Fatalf("the directory was fetched %d times for two seats", requests)
			}
			digest, size := ref["sha256"].(string), ref["size_bytes"].(int)
			for _, seat := range []string{first, second} {
				staged := rig.staged(seat, 1)
				sum := sha256.Sum256(staged)
				if len(staged) != size || hex.EncodeToString(sum[:]) != digest {
					t.Fatalf("%s's program got %d bytes, not the directory's", seat, len(staged))
				}
			}
			fetched := regexp.MustCompile(fmt.Sprintf(`(?m)^seat (%s|%s): seat directory of epoch 1 fetched: %d seats, %d bytes, sha256 %s in \S+ \(1 attempt\(s\)\)$`,
				first, second, seats, size, digest)).FindAllStringSubmatch(logs.String(), -1)
			reused := regexp.MustCompile(fmt.Sprintf(`(?m)^seat (%s|%s): seat directory of epoch 1 reused: %d seats, sha256 %s$`,
				first, second, seats, digest)).FindAllStringSubmatch(logs.String(), -1)
			if len(fetched) != 1 || len(reused) != 1 || fetched[0][1] == reused[0][1] {
				t.Fatalf("log:\n%s", logs.String())
			}
			t.Log(fetched[0][0])
			t.Log(reused[0][0])
		})
	}
}

func TestSeatLanesRefuseOtherDirectory(t *testing.T) {
	logs := captureLog(t)
	seat := wideSeat(0, 1)
	rig := newWideRig(t, 2, 3, seat)
	first := rig.server.Put(t, wideRun, rig.directory(1))
	if err := rig.apply(seat, rig.seatStreams(t, seat, 1, first)); err != nil {
		t.Fatal(err)
	}
	previous := rig.staged(seat, 1)
	if previous == nil {
		t.Fatal("the first directory is not staged")
	}
	second := rig.server.Put(t, wideRun, rig.directory(2))
	right := computetest.DirectoryJCS(t, rig.directory(2))
	rig.server.Replace(second, computetest.DirectoryJCS(t, map[string]any{"schema": runcontrol.RunDirectorySchema, "run_id": wideRun, "epoch": 2,
		"shards": map[string]any{}, "seats": []any{}}))
	missing := map[string]any{}
	for key, value := range second {
		missing[key] = value
	}
	missing["sha256"] = strings.Repeat("0", 64)
	missing["url"] = strings.ReplaceAll(second["url"].(string), second["sha256"].(string), missing["sha256"].(string))
	for index, check := range []struct {
		name    string
		ref     map[string]any
		refused string
	}{
		{"other bytes than the ref names", second, "the fetched directory is not the one named"},
		{"a directory the coordinator does not hold", missing, "HTTP 404"},
		{"the directory of another epoch", first, `invalid_value at "directory.epoch"`},
	} {
		err := rig.apply(seat, rig.seatStreams(t, seat, 2, check.ref))
		if err == nil || !strings.Contains(err.Error(), check.refused) {
			t.Fatalf("%s: applied, or refused for another cause: %v", check.name, err)
		}
		if refusals := strings.Count(logs.String(), fmt.Sprintf("seat %s: seat directory of epoch 2 refused: ", seat)); refusals != index+1 {
			t.Fatalf("%s: %d refusals in the log:\n%s", check.name, refusals, logs.String())
		}
		if rig.staged(seat, 2) != nil || !bytes.Equal(rig.staged(seat, 1), previous) {
			t.Fatalf("%s: the seat lost its previous directory", check.name)
		}
	}
	rig.server.Replace(second, right)
	if err := rig.apply(seat, rig.seatStreams(t, seat, 2, second)); err != nil {
		t.Fatal(err)
	}
	if requests := rig.server.Requests(second); requests != 2 || !bytes.Equal(rig.staged(seat, 2), right) {
		t.Fatalf("the directory sent again is not fetched again (%d requests in all) and staged", requests)
	}
}

func TestSeatLanesFetchAgainAfterRestart(t *testing.T) {
	seat := wideSeat(0, 0)
	rig := newWideRig(t, 1, 2, seat)
	ref := rig.server.Put(t, wideRun, rig.directory(1))
	message := rig.seatStreams(t, seat, 1, ref)
	if err := rig.apply(seat, message); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.lanes.DetachLanes(context.Background(), runseat.LaneSeat{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat}); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewSeatLanes(rig.lanes.scratch, "node_wide_test", nil, loopbackDirectories())
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.AttachLanes(context.Background(), runseat.LaneAttach{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat,
		Workspace: runseat.WorkspaceDirectory(restarted.scratch, "att_"+seat), Streams: rig.streams}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = restarted.DetachLanes(context.Background(), runseat.LaneSeat{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat})
	})
	if err := restarted.ApplyLanes(context.Background(), runseat.LaneStreams{RunID: wideRun, SeatID: seat, AttemptID: "att_" + seat,
		Streams: message}); err != nil {
		t.Fatal(err)
	}
	if rig.server.Requests(ref) != 2 {
		t.Fatalf("the restarted lane host fetched the directory %d times in all", rig.server.Requests(ref))
	}
	elsewhere, err := NewSeatLanes(t.TempDir(), "node_wide_test", nil, NewSeatDirectories(nil, []string{"registry.beam.test"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := elsewhere.directories.fetch(context.Background(), message); err == nil || !strings.Contains(err.Error(), "not allowed by Worker policy") {
		t.Fatalf("a directory fetched from a host the Worker does not download from: %v", err)
	}
}
