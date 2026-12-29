package packager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/usage"
)

const (
	testSession     = "msn_finalise0000000000000000a"
	testRecordingID = "mrec_finalise00000000000000000a"
	testPrefix      = "media/mprj_test/" + testSession + "/" + testRecordingID + "/"
)

func testTopology(pull string) *mc.Topology {
	project := "mprj_test"
	now := time.Now()
	return &mc.Topology{SchemaVersion: "media-topology/v1", SessionID: testSession, ProjectID: &project, DeliveryProfile: mc.DeliveryBroadcast,
		Epoch: 1, Revision: 1, IssuedAtMS: now.UnixMilli(), ExpiresAtMS: now.Add(time.Hour).UnixMilli(),
		Protection: mc.TopologyProtection{Mode: "public"}, Tokens: mc.TopologyTokens{Audience: "beam-media"},
		Nodes: []mc.TopologyNode{
			{NodeID: "transcode-1", Role: mc.RoleTranscode, State: "active", Endpoints: []mc.TopologyEndpoint{{Kind: "pull", URL: pull}}},
			{NodeID: "package-1", Role: mc.RolePackage, State: "active", Endpoints: []mc.TopologyEndpoint{}},
		},
		Links:     []mc.TopologyLink{{Parent: "transcode-1", Child: "package-1"}},
		Ladder:    &mc.TranscodeLadder{Video: []mc.VideoRendition{{RenditionID: "720p", Codec: "h264", Width: 1280, Height: 720, FPSMax: 30, BitrateBPS: 3_000_000}}, Audio: []mc.AudioRendition{}, GOPMS: 2_000},
		Packaging: &mc.TopologyPackaging{SegmentMS: 2_000, PartMS: 500, DVRWindowS: 7_200, Recording: true},
		View:      &mc.TopologyView{NodeID: "package-1"},
	}
}

type recordedEvents struct {
	mu     sync.Mutex
	events []any
	final  []any
}

func (e *recordedEvents) event(body any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, body)
}

func (e *recordedEvents) finalEvent(_ context.Context, body any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.final = append(e.final, body)
}

func (e *recordedEvents) snapshot() (events, final []any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]any(nil), e.events...), append([]any(nil), e.final...)
}

func TestPackagerCancelFinalisesRecording(t *testing.T) {
	fragments := 3
	parent := httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if !strings.HasSuffix(request.URL.Path, "/720p") {
			http.NotFound(response, request)
			return
		}
		flusher := response.(http.Flusher)
		_, _ = response.Write(testInit(t))
		for index := range fragments {
			_, _ = response.Write(testFragment(t, index, 2*time.Second))
		}
		flusher.Flush()
		<-request.Context().Done()
	}))
	defer parent.Close()

	bucketDir, stateDir, cacheDir := t.TempDir(), t.TempDir(), t.TempDir()
	bucket, err := broadcast.OpenBucket(broadcast.BucketConfig{URL: "file://" + bucketDir})
	if err != nil {
		t.Fatal(err)
	}
	key, err := usage.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	reporter, err := usage.New(usage.Config{SessionID: testSession, NodeID: "package-1", WorkerID: "worker-1", Role: mc.RolePackage,
		WorkloadID: "mwl_" + testSession + "_package-1_g1"}, key)
	if err != nil {
		t.Fatal(err)
	}
	generation := int64(1)
	spec := &broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "mwl_" + testSession + "_package-1_g1"},
		Details: broadcast.Details{SessionID: testSession, NodeID: "package-1", Role: mc.RolePackage,
			Recording: &mc.NodeRecording{RecordingID: testRecordingID, BucketPrefix: testPrefix, Generation: &generation}},
		Topology: testTopology(parent.URL + "/v1/pull/" + testSession)}
	node, err := broadcast.NewNode(spec, "worker-1", reporter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	events := &recordedEvents{}
	env := &broadcast.Env{
		Config: broadcast.Config{WorkerID: "worker-1", PublicHost: "127.0.0.1", CacheDir: cacheDir, RecordingCheckpoint: time.Hour,
			UpstreamInsecure: true},
		Router: &broadcast.Router{}, Node: node, Emitter: broadcast.NewEmitterWithFinal(events.event, events.finalEvent),
		Usage: broadcast.NewUsage(reporter), Bucket: bucket, StateDir: stateDir,
		Hooks: broadcast.Hooks{URL: func(path string) (string, error) { return "https://127.0.0.1" + path, nil },
			Hostname: func() *string { return nil }, SetEndpoints: func([]mc.TopologyEndpoint) {}, SetLoad: func(func() mc.NodeLoad) {}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, env) }()

	segments := filepath.Join(bucketDir, filepath.FromSlash(testPrefix), "g1", "720p")
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, _ := os.ReadDir(segments)
		if len(entries) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("the packager stored %d objects, want the init and two segments", len(entries))
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled packager did not end")
	}

	_, final := events.snapshot()
	var ready *mc.RecordingReadyBody
	for _, event := range final {
		if body, ok := event.(mc.RecordingReadyBody); ok {
			ready = &body
		}
	}
	if ready == nil {
		t.Fatalf("a cancelled packager reported no recording_ready on the reliable path (final events: %#v)", final)
	}
	if ready.ManifestPath != testPrefix+"g1/master.m3u8" || ready.DurationMS != 6_000 || ready.Bytes <= 0 {
		t.Fatalf("recording_ready %+v: want the generation's master and its 6 s (three segments, the open one closed)", *ready)
	}
	raw, err := os.ReadFile(filepath.Join(bucketDir, filepath.FromSlash(testPrefix), "g1", "recording.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file mc.RecordingFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if !file.Complete || file.DurationMS != 6_000 {
		t.Fatalf("recording.json complete %v, duration %d ms: want the finalised generation", file.Complete, file.DurationMS)
	}
	if _, err := os.Stat(filepath.Join(bucketDir, filepath.FromSlash(testPrefix), "g1", "master.m3u8")); err != nil {
		t.Fatalf("the generation's master playlist is missing: %v", err)
	}
}
