package record

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

const (
	testSession   = "msn_record"
	testRecording = "mrec_record00000000000000000000"
	testPrefix    = "media/mprj_test/" + testSession + "/" + testRecording + "/"
)

type memoryBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	fail    func(key string) bool
}

func (b *memoryBucket) Put(_ context.Context, key string, body []byte, _ string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail != nil && b.fail(key) {
		return errors.New("refused")
	}
	b.objects[key] = append([]byte(nil), body...)
	return nil
}

func (b *memoryBucket) Get(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	body, ok := b.objects[key]
	if !ok {
		return nil, broadcast.ErrObjectNotFound
	}
	return body, nil
}

func (b *memoryBucket) object(t *testing.T, name string) []byte {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	body, ok := b.objects[name]
	if !ok {
		t.Fatalf("%s was not stored", name)
	}
	return body
}

type testSigner struct{ key ed25519.PrivateKey }

func (s testSigner) Sign(schema string, payload []byte) mc.SignedEnvelope {
	return mc.SignEnvelope(schema, payload, s.key)
}

func (s testSigner) NodeKey() string { return mc.B64URL(s.key.Public().(ed25519.PublicKey)) }

type events struct {
	mu     sync.Mutex
	events []any
	final  []any
}

func (e *events) event(body any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, body)
}

func (e *events) finalEvent(_ context.Context, body any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.final = append(e.final, body)
}

type fixture struct {
	bucket   *memoryBucket
	signer   testSigner
	stateDir string
	events   *events
	env      *broadcast.Env
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	return &fixture{bucket: &memoryBucket{objects: map[string][]byte{}}, signer: testSigner{key: key}, stateDir: t.TempDir()}
}

func (f *fixture) writer(t *testing.T, generation int64, resumed bool) (*writer, error) {
	t.Helper()
	project := "mprj_test"
	topology := &mc.Topology{SchemaVersion: "media-topology/v1", SessionID: testSession, ProjectID: &project,
		DeliveryProfile: mc.DeliveryInteractive, Epoch: 1, Revision: 1, ExpiresAtMS: time.Now().Add(time.Hour).UnixMilli(),
		Protection: mc.TopologyProtection{Mode: "e2ee"}, View: &mc.TopologyView{NodeID: "record-1"},
		Nodes: []mc.TopologyNode{{NodeID: "sfu-1", Role: mc.RoleSFU, State: "active"}, {NodeID: "record-1", Role: mc.RoleRecord, State: "active"}},
		Links: []mc.TopologyLink{{Parent: "sfu-1", Child: "record-1"}}}
	spec := &broadcast.Spec{Identity: contracts.RoomWorkloadIdentity{WorkloadID: "wl-record-1"},
		Details: broadcast.Details{SessionID: testSession, NodeID: "record-1", Role: mc.RoleRecord,
			Recording: &mc.NodeRecording{RecordingID: testRecording, BucketPrefix: testPrefix, Generation: &generation}}, Topology: topology}
	node, err := broadcast.NewNode(spec, "worker-1", f.signer, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.events = &events{}
	f.env = &broadcast.Env{Config: broadcast.Config{RecordingCheckpoint: time.Hour}, Node: node,
		Emitter: broadcast.NewEmitterWithFinal(f.events.event, f.events.finalEvent), Bucket: f.bucket, StateDir: f.stateDir, Resumed: resumed}
	w := newWriter(f.env, *spec.Details.Recording)

	w.putObject = func(ctx context.Context, bucket broadcast.Bucket, key string, body []byte) error {
		return bucket.Put(ctx, key, body, "")
	}
	if err := w.open(context.Background(), f.env); err != nil {
		return nil, err
	}
	if !w.start() {
		t.Fatal("the writer did not start")
	}
	return w, nil
}

func generationObject(generation int64, name string) string {
	return mc.RecordingGenerationPrefix(testPrefix, generation) + name
}

func frame(n int, key bool) []byte {
	data := bytes.Repeat([]byte{0xa5}, n)
	if key {
		data[0] = 0x10
	}
	return data
}

func participant(id, identity string) mc.Participant {
	name, meta := "Ada Lovelace", `{"email":"ada@example.com"}`
	return mc.Participant{ParticipantID: id, Identity: identity, Name: &name, Role: mc.RolePublish, Meta: &meta}
}

func track(id, participantID, kind string) mc.Track {
	codec, source := "opus", "microphone"
	if kind == "video" {
		codec, source = "vp8", "camera"
	}
	return mc.Track{TrackID: id, ParticipantID: participantID, Kind: kind, Source: source, Codec: codec}
}

func rosterOfSession(participants []mc.Participant, tracks []mc.Track) roster {
	value := newRoster()
	for _, p := range participants {
		if record, ok := timelineParticipant(p); ok {
			value.participants[record.ParticipantID] = record
		}
	}
	for _, t := range tracks {
		if record, ok := timelineTrack(t); ok {
			value.tracks[record.TrackID] = record
		}
	}
	return value
}

func TestChunkRoundTrip(t *testing.T) {
	f := newFixture(t)
	w, err := f.writer(t, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	w.snapshot(rosterOfSession([]mc.Participant{participant("p_ada", "ada")}, []mc.Track{track("t_cam", "p_ada", "video")}))
	start := uint64(time.Now().UnixMicro())
	w.frame("t_cam", mc.SFrameChunkRecord{AtUS: start, RTPTimestamp: 90_000, Layer: 2, Flags: mc.SFrameChunkFlagKeyFrame, Frame: frame(1200, true)}, true)

	w.frame("t_cam", mc.SFrameChunkRecord{AtUS: start - 5, RTPTimestamp: 93_000, Layer: 2, Frame: frame(800, false)}, false)
	w.frame("t_cam", mc.SFrameChunkRecord{AtUS: start + 40_000, RTPTimestamp: 96_000, Layer: 1,
		Flags: mc.SFrameChunkFlagKeyFrame | mc.SFrameChunkFlagDiscontinuity, Frame: frame(600, true)}, false)

	w.frame("t_cam", mc.SFrameChunkRecord{AtUS: start + 10_000_000, RTPTimestamp: 990_000, Layer: 1, Frame: frame(500, false)}, false)
	w.frame("t_cam", mc.SFrameChunkRecord{AtUS: start + 10_040_000, RTPTimestamp: 993_600, Layer: 1, Frame: frame(500, false)}, false)
	w.finish()

	records, err := mc.ParseSFrameChunk(f.bucket.object(t, generationObject(1, "tracks/t_cam/c0.sfr")))
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 4 {
		t.Fatalf("chunk 0 holds %d frames, want the 4 of its first 10 s", len(records))
	}
	if records[0].Flags != mc.SFrameChunkFlagKeyFrame || records[0].Layer != 2 || records[0].RTPTimestamp != 90_000 ||
		!bytes.Equal(records[0].Frame, frame(1200, true)) {
		t.Fatalf("first record %+v", records[0])
	}
	if records[1].AtUS != start {
		t.Fatalf("a frame stamped before the previous one has at_us %d, want %d", records[1].AtUS, start)
	}
	if records[2].Flags != mc.SFrameChunkFlagKeyFrame|mc.SFrameChunkFlagDiscontinuity || records[2].Layer != 1 {
		t.Fatalf("the layer switch record %+v", records[2])
	}
	next, err := mc.ParseSFrameChunk(f.bucket.object(t, generationObject(1, "tracks/t_cam/c1.sfr")))
	if err != nil || len(next) != 1 {
		t.Fatalf("chunk 1: %d records, %v", len(next), err)
	}

	g := newFixture(t)
	refused := true
	g.bucket.fail = func(key string) bool { return refused && strings.HasSuffix(key, "/c0.sfr") }
	w, err = g.writer(t, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	w.snapshot(rosterOfSession(nil, nil))
	w.frame("t_mic", mc.SFrameChunkRecord{AtUS: start, Frame: frame(80, false)}, true)
	w.closeTrack("t_mic")
	deadline := time.Now().Add(30 * time.Second)
	for {
		w.mu.Lock()
		failed := w.gapNext["t_mic"]
		w.mu.Unlock()
		if failed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refused chunk was not reported")
		}
		time.Sleep(10 * time.Millisecond)
	}
	refused = false
	w.frame("t_mic", mc.SFrameChunkRecord{AtUS: start + 20_000, Frame: frame(80, false)}, false)
	w.finish()
	records, err = mc.ParseSFrameChunk(g.bucket.object(t, generationObject(1, "tracks/t_mic/c0.sfr")))
	if err != nil || len(records) != 1 || records[0].Flags != mc.SFrameChunkFlagDiscontinuity {
		t.Fatalf("the chunk after a lost one: %+v, %v", records, err)
	}
	if final := g.events.final; len(final) != 1 || final[0].(mc.RecordingFailedBody).Reason != "upload_failed" {
		t.Fatalf("a generation that lost a chunk reports %#v, want recording_failed upload_failed", final)
	}
}

func TestTimelineDropsNameAndMeta(t *testing.T) {
	f := newFixture(t)
	w, err := f.writer(t, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	w.snapshot(rosterOfSession([]mc.Participant{participant("p_ada", "ada")}, []mc.Track{track("t_mic", "p_ada", "audio")}))
	bob := participant("p_bob", "bob")
	joined, _ := timelineParticipant(bob)
	w.event(mc.RecordTimelineEvent{Type: mc.RecordEventParticipantJoined, Participant: &joined})
	w.event(mc.RecordTimelineEvent{Type: mc.RecordEventParticipantJoined, Participant: &joined})
	published, _ := timelineTrack(track("t_bob", "p_bob", "video"))
	w.event(mc.RecordTimelineEvent{Type: mc.RecordEventTrackPublished, Track: &published})
	w.event(muteEvent("t_bob", "p_bob", true))
	w.event(muteEvent("t_bob", "p_bob", true))
	dominant := "p_bob"
	w.activeSpeakers([]mc.Speaker{{ParticipantID: "p_bob", TrackID: "t_bob", LevelDBov: -20}}, &dominant)
	w.activeSpeakers([]mc.Speaker{{ParticipantID: "p_bob", TrackID: "t_bob", LevelDBov: -30}}, &dominant)
	w.event(mc.RecordTimelineEvent{Type: mc.RecordEventParticipantLeft, ParticipantID: "p_ada"})
	w.frame("t_bob", mc.SFrameChunkRecord{AtUS: uint64(time.Now().UnixMicro()), Flags: mc.SFrameChunkFlagKeyFrame, Frame: frame(100, true)}, true)
	w.finish()

	body := f.bucket.object(t, generationObject(1, "timeline/t0.json"))
	if bytes.Contains(body, []byte("Ada Lovelace")) || bytes.Contains(body, []byte("example.com")) ||
		bytes.Contains(body, []byte(`"name"`)) || bytes.Contains(body, []byte(`"meta"`)) {
		t.Fatalf("the timeline carries a name or meta: %s", body)
	}
	page, err := mc.ValidateRecordTimelinePageJSON(body)
	if err != nil {
		t.Fatalf("timeline page: %v\n%s", err, body)
	}
	var kinds []string
	for _, event := range page.Events {
		kinds = append(kinds, event.Type)
	}
	want := []string{mc.RecordEventState, mc.RecordEventParticipantJoined, mc.RecordEventTrackPublished, mc.RecordEventTrackMuted,
		mc.RecordEventActiveSpeakers, mc.RecordEventParticipantLeft}
	if !slices.Equal(kinds, want) {
		t.Fatalf("timeline events %v, want %v", kinds, want)
	}
	if state := page.Events[0]; len(state.Participants) != 1 || state.Participants[0].Kind != mc.KindHuman || len(state.Tracks) != 1 {
		t.Fatalf("state event %+v: want ada (kind written) and her microphone", state)
	}
	if !strings.Contains(string(body), `"kind":"human"`) {
		t.Fatalf("a participant's kind is always written: %s", body)
	}
}

func TestIndexPagesVerifyWithTheNodeKey(t *testing.T) {
	f := newFixture(t)
	w, err := f.writer(t, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	w.snapshot(rosterOfSession([]mc.Participant{participant("p_ada", "ada")},
		[]mc.Track{track("t_mic", "p_ada", "audio"), track("t_cam", "p_ada", "video")}))
	start := uint64(time.Now().UnixMicro())
	for index := range 50 {
		at := start + uint64(index)*20_000
		w.frame("t_mic", mc.SFrameChunkRecord{AtUS: at, RTPTimestamp: uint32(index * 960), Frame: frame(90, false)}, index == 0)
		w.frame("t_cam", mc.SFrameChunkRecord{AtUS: at, RTPTimestamp: uint32(index * 3000), Layer: 2, Frame: frame(1000, index == 0)}, index == 0)
	}
	w.finish()

	if started := f.events.events; len(started) != 1 || started[0].(mc.RecordingStartedBody).RecordingID != testRecording {
		t.Fatalf("events %#v, want recording_started", started)
	}
	if len(f.events.final) != 1 {
		t.Fatalf("final events %#v", f.events.final)
	}
	ready, ok := f.events.final[0].(mc.RecordingReadyBody)
	if !ok || ready.ManifestPath != generationObject(1, "recording.json") || ready.Bytes <= 0 {
		t.Fatalf("final event %#v, want recording_ready with g1/recording.json", f.events.final[0])
	}
	file, err := mc.ValidateSFrameRecordingFileJSON(f.bucket.object(t, generationObject(1, "recording.json")))
	if err != nil {
		t.Fatal(err)
	}
	if !file.Complete || file.Generation != 1 || file.TimelinePages != 1 || file.IndexPages != 1 || len(file.Tracks) != 2 ||
		file.RecordNodeKey != f.signer.NodeKey() || file.Bytes != ready.Bytes {
		t.Fatalf("recording.json %+v", file)
	}
	var envelope mc.SignedEnvelope
	if err := json.Unmarshal(f.bucket.object(t, generationObject(1, "index-0.json")), &envelope); err != nil {
		t.Fatal(err)
	}
	public := f.signer.key.Public().(ed25519.PublicKey)
	page, err := mc.OpenRecordIndexPage(envelope, mc.RecordIndexExpectation{RecordingID: testRecording, SessionID: testSession,
		NodeID: "record-1", PublicKey: public, Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Ended || len(page.Entries) != 3 {
		t.Fatalf("index page ended %v with %d entries, want the ended page of two chunks and a timeline page", page.Ended, len(page.Entries))
	}
	for _, entry := range page.Entries {
		if !mc.CheckRecordObject(*page, entry.URI, f.bucket.object(t, generationObject(1, entry.URI))) {
			t.Fatalf("%s does not verify against the index", entry.URI)
		}
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := mc.OpenRecordIndexPage(envelope, mc.RecordIndexExpectation{RecordingID: testRecording, SessionID: testSession,
		NodeID: "record-1", PublicKey: other.Public().(ed25519.PublicKey), Generation: 1}); err == nil {
		t.Fatal("an index page opened with another key")
	}
}

func TestGenerationHandover(t *testing.T) {
	f := newFixture(t)
	w, err := f.writer(t, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	session := []mc.Participant{participant("p_ada", "ada")}
	w.snapshot(rosterOfSession(session, []mc.Track{track("t_mic", "p_ada", "audio")}))
	start := uint64(time.Now().UnixMicro())
	w.frame("t_mic", mc.SFrameChunkRecord{AtUS: start, Frame: frame(90, false)}, true)
	w.mu.Lock()
	w.queueCheckpointLocked(false, nil)
	w.mu.Unlock()

	w.mu.Lock()
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()
	w.loopStop()
	<-w.done
	w.index.Close()
	if file, err := mc.ValidateSFrameRecordingFileJSON(f.bucket.object(t, generationObject(1, "recording.json"))); err != nil || file.Complete {
		t.Fatalf("checkpoint recording.json %+v, %v: want complete false", file, err)
	}

	w, err = f.writer(t, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.events.events) != 0 {
		t.Fatalf("a resumed generation reported %#v", f.events.events)
	}

	w.snapshot(rosterOfSession(session, []mc.Track{track("t_mic", "p_ada", "audio"), track("t_cam", "p_ada", "video")}))
	w.frame("t_mic", mc.SFrameChunkRecord{AtUS: start + 1_000_000, Frame: frame(90, false)}, true)
	w.finish()
	records, err := mc.ParseSFrameChunk(f.bucket.object(t, generationObject(1, "tracks/t_mic/c1.sfr")))
	if err != nil || len(records) != 1 || records[0].Flags != mc.SFrameChunkFlagDiscontinuity {
		t.Fatalf("the resumed track's chunk c1: %+v, %v", records, err)
	}
	page, err := mc.ValidateRecordTimelinePageJSON(f.bucket.object(t, generationObject(1, "timeline/t1.json")))
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != mc.RecordEventTrackPublished {
		t.Fatalf("the resumed timeline page: %+v, %v", page, err)
	}
	file, err := mc.ValidateSFrameRecordingFileJSON(f.bucket.object(t, generationObject(1, "recording.json")))
	if err != nil || !file.Complete || file.Tracks[0].Chunks != 2 || file.TimelinePages != 2 {
		t.Fatalf("finalised recording.json %+v, %v", file, err)
	}

	lost := newFixture(t)
	if _, err := lost.writer(t, 1, true); !errors.Is(err, broadcast.ErrRecordingStateLost) {
		t.Fatalf("a restart without the index: %v", err)
	}
	if final := lost.events.final; len(final) != 1 || final[0].(mc.RecordingFailedBody).Reason != "recording_state_lost" {
		t.Fatalf("final events %#v, want recording_failed recording_state_lost", final)
	}

	next := &fixture{bucket: f.bucket, signer: f.signer, stateDir: t.TempDir()}
	w, err = next.writer(t, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	w.snapshot(rosterOfSession(session, []mc.Track{track("t_mic", "p_ada", "audio")}))
	w.frame("t_mic", mc.SFrameChunkRecord{AtUS: start + 2_000_000, Frame: frame(90, false)}, true)
	w.finish()
	page, err = mc.ValidateRecordTimelinePageJSON(f.bucket.object(t, generationObject(2, "timeline/t0.json")))
	if err != nil || page.Generation != 2 || page.Events[0].Type != mc.RecordEventState {
		t.Fatalf("generation 2's first timeline page %+v, %v", page, err)
	}
	if records, err := mc.ParseSFrameChunk(f.bucket.object(t, generationObject(2, "tracks/t_mic/c0.sfr"))); err != nil ||
		records[0].Flags != 0 {
		t.Fatalf("generation 2's first chunk %+v, %v", records, err)
	}
	if ready := next.events.final[0].(mc.RecordingReadyBody); ready.ManifestPath != generationObject(2, "recording.json") {
		t.Fatalf("generation 2 ready %+v", ready)
	}
}

func TestEmptyGeneration(t *testing.T) {
	f := newFixture(t)
	w, err := f.writer(t, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	w.snapshot(rosterOfSession([]mc.Participant{participant("p_ada", "ada")}, nil))
	w.finish()
	if final := f.events.final; len(final) != 1 || final[0].(mc.RecordingFailedBody).Reason != "empty" {
		t.Fatalf("final events %#v, want recording_failed empty", final)
	}
}

func TestSelectorFallsBackAndReturns(t *testing.T) {
	s := newSelector()
	now := time.Now()
	low := &binding{trackID: "t_cam", rid: "q", spatial: 0}
	high := &binding{trackID: "t_cam", rid: "f", spatial: 2}
	s.bind(low, now)
	s.bind(high, now)
	if d := s.frame(low, true, false, now); d.write {
		t.Fatalf("a lower layer's key frame while the highest may still send: %+v", d)
	}
	if ask := s.pending(now); ask != high {
		t.Fatalf("the highest layer is asked for a key frame: %+v", ask)
	}
	d := s.frame(high, true, false, now.Add(100*time.Millisecond))
	if !d.write || d.flags != mc.SFrameChunkFlagKeyFrame || !d.restart {
		t.Fatalf("the highest layer's first key frame: %+v", d)
	}
	if d := s.frame(low, false, false, now.Add(200*time.Millisecond)); d.write {
		t.Fatalf("a lower layer's frame was recorded: %+v", d)
	}

	later := now.Add(2500 * time.Millisecond)
	if d := s.frame(low, false, false, later); d.write || d.ask != low {
		t.Fatalf("a delta frame of the fallback layer: %+v", d)
	}
	if d := s.frame(low, true, false, later.Add(10*time.Millisecond)); !d.write ||
		d.flags != mc.SFrameChunkFlagKeyFrame|mc.SFrameChunkFlagDiscontinuity || d.restart {
		t.Fatalf("the fallback key frame: %+v", d)
	}

	resumed := later.Add(time.Second)
	if d := s.frame(high, false, false, resumed); d.write {
		t.Fatalf("a delta frame of the resumed layer: %+v", d)
	}
	if d := s.frame(low, false, false, resumed.Add(5*time.Millisecond)); !d.write || d.flags != 0 {
		t.Fatalf("the current layer until the switch: %+v", d)
	}
	if d := s.frame(high, true, false, resumed.Add(10*time.Millisecond)); !d.write ||
		d.flags != mc.SFrameChunkFlagKeyFrame|mc.SFrameChunkFlagDiscontinuity {
		t.Fatalf("back to the highest layer: %+v", d)
	}
	if d := s.frame(high, false, true, resumed.Add(50*time.Millisecond)); !d.write || d.flags != mc.SFrameChunkFlagDiscontinuity {
		t.Fatalf("a frame after lost packets: %+v", d)
	}
}
