package packager

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	mp4codecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

var (
	testSPS = []byte{0x67, 0x42, 0xc0, 0x1f, 0xd9, 0x00, 0xf0, 0x11, 0x7e, 0xf0, 0x11, 0x00, 0x00, 0x03, 0x00, 0x01,
		0x00, 0x00, 0x03, 0x00, 0x30, 0x8f, 0x18, 0x32, 0x48}
	testPPS = []byte{0x68, 0xcb, 0x8c, 0xb2}
)

const testTimescale = 90_000

func testInit(t *testing.T) []byte {
	t.Helper()
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: testTimescale, Codec: &mp4codecs.H264{SPS: testSPS, PPS: testPPS}}}}
	var buffer seekablebuffer.Buffer
	if err := init.Marshal(&buffer); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func testFragment(t *testing.T, index int, duration time.Duration) []byte {
	t.Helper()
	ticks := uint64(duration) * testTimescale / uint64(time.Second)
	part := fmp4.Part{SequenceNumber: uint32(index + 1), Tracks: []*fmp4.PartTrack{{ID: 1, BaseTime: uint64(index) * ticks,
		Samples: []*fmp4.Sample{{Duration: uint32(ticks), Payload: bytes.Repeat([]byte{byte(index)}, 256)}}}}}
	var buffer seekablebuffer.Buffer
	if err := part.Marshal(&buffer); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func feed(t *testing.T, rend *rendition, count int) {
	t.Helper()
	if err := rend.setInit(testInit(t)); err != nil {
		t.Fatal(err)
	}
	for index := range count {
		if err := rend.addFragment(testFragment(t, index, 2*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
}

func completeSegments(rend *rendition) (complete, inMemory int, oldest *segment) {
	rend.mu.Lock()
	defer rend.mu.Unlock()
	for _, seg := range rend.segments {
		if !seg.complete {
			continue
		}
		if oldest == nil {
			oldest = seg
		}
		complete++
		if seg.data != nil {
			inMemory++
		}
	}
	return complete, inMemory, oldest
}

func TestDVRWindowKeptOnDisk(t *testing.T) {
	dir := t.TempDir()
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, dir, nil)
	feed(t, rend, 121)
	complete, inMemory, oldest := completeSegments(rend)
	if complete != 120 {
		t.Fatalf("the window holds %d complete segments, want all 120 (240 s of a 7,200 s window)", complete)
	}
	if inMemory > memorySegments {
		t.Fatalf("%d segments kept in memory, want at most %d (the rest on disk)", inMemory, memorySegments)
	}
	body, err := rend.playlist(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if listed := strings.Count(string(body), "#EXTINF:"); listed != 120 {
		t.Fatalf("the live playlist lists %d segments, want 120", listed)
	}
	name := filepath.Base(oldest.path)
	data, ok := rend.object(name)
	if !ok || len(data) == 0 {
		t.Fatalf("the oldest DVR segment %s is not served", name)
	}
	if onDisk, err := os.ReadFile(oldest.path); err != nil || !bytes.Equal(onDisk, data) {
		t.Fatalf("the oldest DVR segment is not served from the DVR store: %v", err)
	}
}

func TestDVRWindowEvictsPastWindow(t *testing.T) {
	dir := t.TempDir()
	rend := newRendition("720p", true, 2_000, 500, 60, 3, dir, nil)
	feed(t, rend, 101)
	complete, _, oldest := completeSegments(rend)
	if complete < 30 || complete > 31 {
		t.Fatalf("a 60 s window holds %d segments of 2 s, want 30 or 31", complete)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != complete {
		t.Fatalf("the DVR store holds %d files for %d segments: evicted segments must leave the disk", len(entries), complete)
	}
	if _, err := os.Stat(oldest.path); err != nil {
		t.Fatalf("the oldest kept segment is not on disk: %v", err)
	}
}

func TestDVRWindowWithoutStoreIsBounded(t *testing.T) {
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	feed(t, rend, 121)
	complete, inMemory, _ := completeSegments(rend)
	if complete != memoryWindowSegments || inMemory != memoryWindowSegments {
		t.Fatalf("without a store the window holds %d segments (%d in memory), want %d", complete, inMemory, memoryWindowSegments)
	}
	if !rend.limited {
		t.Fatal("the shortened window is not reported")
	}
}

func TestDVRStoreWriteFailureBoundsMemory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, dir, nil)
	feed(t, rend, 121)
	complete, inMemory, _ := completeSegments(rend)
	if inMemory > memoryWindowSegments || complete > memoryWindowSegments {
		t.Fatalf("with a failing store %d segments (%d in memory) are kept, want at most %d", complete, inMemory, memoryWindowSegments)
	}
	if !rend.storeFailed || !rend.limited {
		t.Fatal("the failing store and the shortened window are not reported")
	}
}

func TestDVRWindowBytes(t *testing.T) {
	topology := testTopology("https://parent.invalid/v1/pull/msn_x")

	if got := dvrWindowBytes(topology.Ladder, 7_200); got != 3_000_000/8*7_200 {
		t.Fatalf("window bytes %d", got)
	}
}

func TestDVRStorePerWorkloadAttempt(t *testing.T) {
	node := func(workloadID string, epoch, attempt uint64) *broadcast.Node {
		return &broadcast.Node{WorkloadID: workloadID, SessionID: "msn_1", NodeID: "package-1",
			Spec: &broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: workloadID, Epoch: epoch, Attempt: attempt}}}
	}
	retiring, successor := node("mwl_msn_1_package-1_g1", 1, 1), node("mwl_msn_1_package-1_g2", 1, 1)
	again, recovered := node("mwl_msn_1_package-1_g1", 1, 2), node("mwl_msn_1_package-1_g1", 2, 1)
	names := map[string]bool{}
	for _, candidate := range []*broadcast.Node{retiring, successor, again, recovered} {
		names[dvrStoreName(candidate)] = true
	}
	if len(names) != 4 {
		t.Fatalf("package workload attempts share DVR stores: %v", names)
	}
	if got := dvrStoreName(retiring); got != "mwl_msn_1_package-1_g1-e1a1" {
		t.Fatalf("store name %q", got)
	}
	if got := dvrStoreName(node("../x", 1, 1)); got != "msn_1-package-1-e1a1" {
		t.Fatalf("an unsafe workload id names the store %q", got)
	}
}
