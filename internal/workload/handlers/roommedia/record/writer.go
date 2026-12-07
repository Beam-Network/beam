package record

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

type writer struct {
	node        *broadcast.Node
	emitter     *broadcast.Emitter
	bucket      broadcast.Bucket
	bucketErr   error
	recordingID string
	generation  int64
	prefix      string
	every       time.Duration
	index       *broadcast.RecordingIndex
	now         func() time.Time
	egress      *atomic.Int64
	putObject   func(ctx context.Context, bucket broadcast.Bucket, key string, body []byte) error
	uploadCtx   context.Context
	stop        context.CancelFunc
	done        chan struct{}
	loopStop    context.CancelFunc
	loopDone    chan struct{}

	mu          sync.Mutex
	cond        *sync.Cond
	jobs        []job
	queued      int64
	closed      bool
	started     bool
	failure     string
	filling     map[string]*openChunk
	known       map[string]bool
	lastUS      map[string]uint64
	gapNext     map[string]bool
	live        roster
	stated      bool
	pending     []mc.RecordTimelineEvent
	lastAtMS    int64
	speakers    string
	startedAtMS int64
	stored      map[string]int64
	order       []string
	pages       int64
	entries     []mc.RecordIndexEntry
	roster      roster
	bytes       int64
	lastFrameUS uint64
	written     map[int]indexPageState
}

type jobKind int

const (
	jobChunk jobKind = iota
	jobTimeline
	jobCheckpoint
)

type job struct {
	kind     jobKind
	track    string
	body     []byte
	lastUS   uint64
	all      bool
	complete bool
	result   chan error
}

type openChunk struct {
	body            []byte
	firstUS, lastUS uint64
}

type indexPageState struct {
	count int
	ended bool
}

type indexLine struct {
	Kind        string      `json:"kind"`
	StartedAtMS int64       `json:"started_at_ms,omitempty"`
	URI         string      `json:"uri,omitempty"`
	SHA256      string      `json:"sha256,omitempty"`
	Bytes       int64       `json:"bytes,omitempty"`
	TrackID     string      `json:"track_id,omitempty"`
	LastUS      uint64      `json:"last_us,omitempty"`
	Roster      *rosterLine `json:"roster,omitempty"`
}

const (
	uploadBacklog    = 256 << 20
	chunkFlagsOffset = 4 + 17
	finishWait       = 3 * time.Minute
)

func newWriter(env *broadcast.Env, recording mc.NodeRecording) *writer {
	w := &writer{node: env.Node, emitter: env.Emitter, bucket: env.Bucket, bucketErr: env.BucketErr,
		recordingID: recording.RecordingID, generation: recording.RecordingGeneration(),
		prefix: mc.RecordingGenerationPrefix(recording.BucketPrefix, recording.RecordingGeneration()),
		every:  env.Config.RecordingCheckpoint, now: time.Now, egress: &env.EgressB, putObject: broadcast.PutRecordingObject, done: make(chan struct{}),
		filling: map[string]*openChunk{}, known: map[string]bool{}, lastUS: map[string]uint64{}, gapNext: map[string]bool{},
		live: newRoster(), stored: map[string]int64{}, roster: newRoster(), written: map[int]indexPageState{}}
	w.cond = sync.NewCond(&w.mu)
	if w.every <= 0 {
		w.every = 300 * time.Second
	}
	return w
}

func (w *writer) open(ctx context.Context, env *broadcast.Env) error {
	if w.bucket == nil {
		return nil
	}
	w.startedAtMS = w.now().UnixMilli()
	if env.StateDir == "" {
		log.Printf("media record %s g%d: no Worker state directory: a restarted Worker cannot resume this generation",
			w.recordingID, w.generation)
		return nil
	}
	index, err := broadcast.OpenRecordingIndex(env.StateDir, w.generation, env.Resumed)
	if errors.Is(err, broadcast.ErrRecordingStateLost) {
		log.Printf("media record %s g%d: the local index is lost: the generation ends here", w.recordingID, w.generation)
		w.emitter.FinalEvent(ctx, mc.RecordingFailedBody{Kind: "recording_failed", RecordingID: w.recordingID, Reason: "recording_state_lost"})
	}
	if err != nil {
		return err
	}
	w.index = index
	if index.Resumed() {
		w.restore(index.Lines())
		return nil
	}
	w.appendIndex(indexLine{Kind: "start", StartedAtMS: w.startedAtMS})
	return nil
}

func (w *writer) restore(lines [][]byte) {
	for _, raw := range lines {
		var line indexLine
		if json.Unmarshal(raw, &line) != nil {
			continue
		}
		switch line.Kind {
		case "start":
			if line.StartedAtMS > 0 {
				w.startedAtMS = line.StartedAtMS
			}
		case "chunk":
			if !mc.RecordChunkURIPattern.MatchString(line.URI) || line.URI != mc.RecordChunkURI(line.TrackID, w.stored[line.TrackID]) {
				continue
			}
			if w.stored[line.TrackID] == 0 {
				w.order = append(w.order, line.TrackID)
			}
			w.stored[line.TrackID]++
			w.entries = append(w.entries, mc.RecordIndexEntry{URI: line.URI, SHA256: line.SHA256, Bytes: line.Bytes})
			w.bytes += line.Bytes
			w.lastFrameUS = max(w.lastFrameUS, line.LastUS)
			w.lastUS[line.TrackID] = max(w.lastUS[line.TrackID], line.LastUS)
			w.known[line.TrackID] = true
		case "timeline":
			if line.URI != mc.RecordTimelineURI(w.pages) || line.Roster == nil {
				continue
			}
			w.pages++
			w.entries = append(w.entries, mc.RecordIndexEntry{URI: line.URI, SHA256: line.SHA256, Bytes: line.Bytes})
			w.bytes += line.Bytes
			w.roster = rosterOf(*line.Roster)
		}
	}
	w.live, w.stated = w.roster.clone(), w.pages > 0
	w.lastAtMS = int64(w.lastFrameUS / 1000)
	log.Printf("media record %s g%d: resumed with %d bytes stored (%d tracks, %d timeline pages)", w.recordingID, w.generation,
		w.bytes, len(w.order), w.pages)
}

func (w *writer) start() bool {
	if w.bucket == nil {
		log.Printf("media record %s g%d: no bucket: %v", w.recordingID, w.generation, w.bucketErr)
		w.emitter.Event(mc.RecordingFailedBody{Kind: "recording_failed", RecordingID: w.recordingID, Reason: "bucket_unavailable"})
		return false
	}
	if !w.index.Resumed() {
		w.emitter.Event(mc.RecordingStartedBody{Kind: "recording_started", RecordingID: w.recordingID})
	}
	w.mu.Lock()
	w.started = true
	w.mu.Unlock()
	w.uploadCtx, w.stop = context.WithCancel(context.Background())
	go w.run()
	loopCtx, cancel := context.WithCancel(context.Background())
	w.loopStop, w.loopDone = cancel, make(chan struct{})
	go w.loop(loopCtx)
	return true
}

func (w *writer) loop(ctx context.Context) {
	defer close(w.loopDone)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	checkpoint := time.NewTicker(w.every)
	defer checkpoint.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			w.closeStale(now)
		case <-checkpoint.C:
			w.mu.Lock()
			w.queueCheckpointLocked(false, nil)
			w.mu.Unlock()
		}
	}
}

func (w *writer) frame(trackID string, record mc.SFrameChunkRecord, restart bool) {
	if len(record.Frame) == 0 || len(record.Frame) > mc.SFrameChunkMaxFrameBytes || record.Layer > 2 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || !w.started {
		return
	}
	if restart && w.known[trackID] {
		record.Flags |= mc.SFrameChunkFlagDiscontinuity
	}
	w.known[trackID] = true
	record.AtUS = max(record.AtUS, w.lastUS[trackID])
	w.lastUS[trackID] = record.AtUS
	chunk := w.filling[trackID]
	if chunk == nil {
		chunk = &openChunk{body: append(make([]byte, 0, 64<<10), mc.SFrameChunkMagic...), firstUS: record.AtUS}
		w.filling[trackID] = chunk
	}
	chunk.body = mc.AppendSFrameChunkRecord(chunk.body, record)
	chunk.lastUS = record.AtUS
	if len(chunk.body)-len(mc.SFrameChunkMagic) >= mc.SFrameChunkCloseBytes || chunk.lastUS-chunk.firstUS >= mc.SFrameChunkMaxMS*1000 {
		w.closeChunkLocked(trackID)
	}
}

func (w *writer) closeTrack(trackID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closeChunkLocked(trackID)
}

func (w *writer) closeStale(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for trackID, chunk := range w.filling {
		if uint64(now.UnixMicro()) >= chunk.firstUS+mc.SFrameChunkMaxMS*1000 {
			w.closeChunkLocked(trackID)
		}
	}
}

func (w *writer) closeChunkLocked(trackID string) {
	chunk := w.filling[trackID]
	if chunk == nil {
		return
	}
	delete(w.filling, trackID)
	if w.queued+int64(len(chunk.body)) > uploadBacklog {
		log.Printf("media record %s g%d: upload backlog: a chunk of %s dropped", w.recordingID, w.generation, trackID)
		w.failLocked("upload_backlog")
		w.gapNext[trackID] = true
		return
	}
	w.queued += int64(len(chunk.body))
	w.pushLocked(job{kind: jobChunk, track: trackID, body: chunk.body, lastUS: chunk.lastUS})
}

func (w *writer) atMS() int64 {
	w.lastAtMS = max(w.lastAtMS, w.now().UnixMilli())
	return w.lastAtMS
}

func (w *writer) snapshot(now roster) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || !w.started {
		return
	}
	if !w.stated {
		event := stateEvent(now)
		event.AtMS = w.atMS()
		w.pending, w.stated = append(w.pending, event), true
		w.live.apply(event)
		return
	}
	for _, event := range changes(w.live, now) {
		w.addLocked(event)
	}
}

func (w *writer) event(event mc.RecordTimelineEvent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || !w.started || !w.stated {
		return
	}
	switch event.Type {
	case mc.RecordEventParticipantJoined:
		if _, known := w.live.participants[event.Participant.ParticipantID]; known {
			return
		}
	case mc.RecordEventParticipantLeft:
		if _, known := w.live.participants[event.ParticipantID]; !known {
			return
		}
	case mc.RecordEventTrackPublished:
		if _, known := w.live.tracks[event.Track.TrackID]; known {
			return
		}
	case mc.RecordEventTrackUnpublished:
		if _, known := w.live.tracks[event.TrackID]; !known {
			return
		}
	case mc.RecordEventTrackMuted, mc.RecordEventTrackUnmuted:
		track, known := w.live.tracks[event.TrackID]
		if !known || track.Muted == (event.Type == mc.RecordEventTrackMuted) {
			return
		}
	}
	w.addLocked(event)
}

func (w *writer) activeSpeakers(speakers []mc.Speaker, dominant *string) {
	event, key := speakersEvent(speakers, dominant)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || !w.started || !w.stated || key == w.speakers {
		return
	}
	w.speakers = key
	w.addLocked(event)
}

func (w *writer) addLocked(event mc.RecordTimelineEvent) {
	event.AtMS = w.atMS()
	w.live.apply(event)
	w.pending = append(w.pending, event)
	if len(w.pending)%mc.RecordTimelinePageMaxEvents == 0 {
		w.pushLocked(job{kind: jobTimeline})
	}
}

func (w *writer) pushLocked(item job) {
	if w.closed {
		if item.result != nil {
			item.result <- errors.New("the writer is closed")
		}
		return
	}
	w.jobs = append(w.jobs, item)
	w.cond.Signal()
}

func (w *writer) queueCheckpointLocked(complete bool, result chan error) {
	tracks := make([]string, 0, len(w.filling))
	for trackID := range w.filling {
		tracks = append(tracks, trackID)
	}
	slices.Sort(tracks)
	for _, trackID := range tracks {
		w.closeChunkLocked(trackID)
	}
	w.pushLocked(job{kind: jobTimeline, all: true})
	w.pushLocked(job{kind: jobCheckpoint, complete: complete, result: result})
}

func (w *writer) next() (job, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.jobs) == 0 && !w.closed {
		w.cond.Wait()
	}
	if len(w.jobs) == 0 {
		return job{}, false
	}
	item := w.jobs[0]
	w.jobs = w.jobs[1:]
	if item.kind == jobChunk {
		w.queued -= int64(len(item.body))
	}
	return item, true
}

func (w *writer) run() {
	defer close(w.done)
	for {
		item, ok := w.next()
		if !ok {
			return
		}
		switch item.kind {
		case jobChunk:
			w.storeChunk(item)
		case jobTimeline:
			w.storeTimeline(item.all)
		case jobCheckpoint:
			err := w.checkpoint(item.complete)
			if err != nil && !errors.Is(err, errNothingStored) {
				log.Printf("media record %s g%d: checkpoint: %v", w.recordingID, w.generation, err)
			}
			if item.result != nil {
				item.result <- err
			}
		}
	}
}

func (w *writer) fail(reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failLocked(reason)
}

func (w *writer) failLocked(reason string) {
	if w.failure == "" {
		w.failure = reason
	}
}

func (w *writer) put(name string, body []byte) error {
	if err := w.putObject(w.uploadCtx, w.bucket, w.prefix+name, body); err != nil {
		return err
	}
	w.egress.Add(int64(len(body)))
	return nil
}

func (w *writer) appendIndex(line indexLine) {
	if w.index == nil {
		return
	}
	if err := w.index.Append(line); err != nil {
		log.Printf("media record %s g%d: local index: %v", w.recordingID, w.generation, err)
	}
}

func sha256Hex(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (w *writer) storeChunk(item job) {
	w.mu.Lock()
	gap := w.gapNext[item.track]
	delete(w.gapNext, item.track)
	w.mu.Unlock()
	if gap && len(item.body) > chunkFlagsOffset {
		item.body[chunkFlagsOffset] |= mc.SFrameChunkFlagDiscontinuity
	}
	uri := mc.RecordChunkURI(item.track, w.stored[item.track])
	if err := w.put(uri, item.body); err != nil {
		log.Printf("media record %s g%d: %s: %v", w.recordingID, w.generation, uri, err)
		w.mu.Lock()
		w.failLocked("upload_failed")
		w.gapNext[item.track] = true
		w.mu.Unlock()
		return
	}
	entry := mc.RecordIndexEntry{URI: uri, SHA256: sha256Hex(item.body), Bytes: int64(len(item.body))}
	w.appendIndex(indexLine{Kind: "chunk", URI: uri, SHA256: entry.SHA256, Bytes: entry.Bytes, TrackID: item.track, LastUS: item.lastUS})
	if w.stored[item.track] == 0 {
		w.order = append(w.order, item.track)
	}
	w.stored[item.track]++
	w.entries = append(w.entries, entry)
	w.bytes += entry.Bytes
	w.lastFrameUS = max(w.lastFrameUS, item.lastUS)
}

func (w *writer) storeTimeline(all bool) {
	for {
		w.mu.Lock()
		count := min(len(w.pending), mc.RecordTimelinePageMaxEvents)
		if count == 0 || !all && count < mc.RecordTimelinePageMaxEvents {
			w.mu.Unlock()
			return
		}
		events := slices.Clone(w.pending[:count])
		w.mu.Unlock()
		page := mc.RecordTimelinePage{SchemaVersion: mc.RecordTimelineSchema, RecordingID: w.recordingID, Generation: w.generation,
			Page: w.pages, Events: events}
		body, err := mc.MarshalWire(page)
		if err == nil {
			_, err = mc.ValidateRecordTimelinePageJSON(body)
		}
		if err != nil {
			log.Printf("media record %s g%d: timeline page %d is invalid (%v): %d events dropped", w.recordingID, w.generation,
				w.pages, err, count)
			w.mu.Lock()
			w.pending = w.pending[count:]
			w.mu.Unlock()
			continue
		}
		uri := mc.RecordTimelineURI(w.pages)
		if err := w.put(uri, body); err != nil {
			log.Printf("media record %s g%d: %s: %v", w.recordingID, w.generation, uri, err)
			w.fail("upload_failed")
			return
		}
		after := w.roster.clone()
		for _, event := range events {
			after.apply(event)
		}
		line := after.line()
		entry := mc.RecordIndexEntry{URI: uri, SHA256: sha256Hex(body), Bytes: int64(len(body))}
		w.appendIndex(indexLine{Kind: "timeline", URI: uri, SHA256: entry.SHA256, Bytes: entry.Bytes, Roster: &line})
		w.roster = after
		w.pages++
		w.entries = append(w.entries, entry)
		w.bytes += entry.Bytes
		w.mu.Lock()
		w.pending = w.pending[count:]
		w.mu.Unlock()
	}
}

var errNothingStored = errors.New("nothing stored yet")

func (w *writer) durationMS() int64 {
	return max(0, int64(w.lastFrameUS/1000)-w.startedAtMS)
}

func (w *writer) checkpoint(complete bool) error {
	if err := w.index.Sync(); err != nil {
		log.Printf("media record %s g%d: sync the local index: %v", w.recordingID, w.generation, err)
	}
	if len(w.order) == 0 || w.pages == 0 {
		return errNothingStored
	}
	pages := (len(w.entries) + mc.RecordIndexPageMaxEntries - 1) / mc.RecordIndexPageMaxEntries
	for k := range pages {
		entries := w.entries[k*mc.RecordIndexPageMaxEntries : min(len(w.entries), (k+1)*mc.RecordIndexPageMaxEntries)]
		state := indexPageState{count: len(entries), ended: complete && k == pages-1}
		if w.written[k] == state {
			continue
		}
		payload, err := mc.MarshalWire(mc.RecordIndexPage{SchemaVersion: mc.RecordIndexSchema, RecordingID: w.recordingID,
			SessionID: w.node.SessionID, NodeID: w.node.NodeID, Generation: w.generation, Page: int64(k), Ended: state.ended,
			Entries: entries})
		if err != nil {
			return err
		}
		envelope, err := mc.MarshalWire(w.node.Sign(mc.RecordIndexSchema, payload))
		if err != nil {
			return err
		}
		if err := w.put(mc.RecordIndexURI(int64(k)), envelope); err != nil {
			return err
		}
		w.written[k] = state
	}
	tracks := make([]mc.SFrameRecordingTrack, 0, len(w.order))
	for _, trackID := range w.order {
		if len(tracks) == mc.SFrameRecordingMaxTracks {
			log.Printf("media record %s g%d: more than %d tracks: recording.json lists the first ones", w.recordingID, w.generation,
				mc.SFrameRecordingMaxTracks)
			break
		}
		tracks = append(tracks, mc.SFrameRecordingTrack{TrackID: trackID, Chunks: w.stored[trackID]})
	}
	file := mc.SFrameRecordingFile{SchemaVersion: mc.SFrameRecordingFileSchema, RecordingID: w.recordingID, SessionID: w.node.SessionID,
		Generation: w.generation, RecordNodeID: w.node.NodeID, RecordNodeKey: w.node.PublicKey(), Complete: complete,
		StartedAtMS: w.startedAtMS, DurationMS: w.durationMS(), Bytes: w.bytes, Tracks: tracks, TimelinePages: w.pages,
		IndexPages: int64(pages), UpdatedAtMS: w.now().UnixMilli()}
	encoded, err := mc.MarshalWire(file)
	if err != nil {
		return err
	}
	if _, err := mc.ValidateSFrameRecordingFileJSON(encoded); err != nil {
		return fmt.Errorf("recording.json: %w", err)
	}
	return w.put("recording.json", encoded)
}

func (w *writer) finish() {
	w.mu.Lock()
	if !w.started || w.closed {
		w.mu.Unlock()
		return
	}
	result := make(chan error, 1)
	w.queueCheckpointLocked(true, result)
	w.closed = true
	w.cond.Broadcast()
	w.mu.Unlock()
	w.loopStop()
	<-w.loopDone
	var err error
	select {
	case err = <-result:
	case <-time.After(finishWait):
		w.fail("upload_timeout")
	}
	w.stop()
	<-w.done
	w.index.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	w.mu.Lock()
	failure := w.failure
	w.mu.Unlock()
	switch {
	case failure != "":
	case errors.Is(err, errNothingStored):
		failure = "empty"
	case err != nil:
		log.Printf("media record %s g%d: final checkpoint: %v", w.recordingID, w.generation, err)
		failure = "upload_failed"
	}
	if failure != "" {
		w.emitter.FinalEvent(ctx, mc.RecordingFailedBody{Kind: "recording_failed", RecordingID: w.recordingID, Reason: failure})
		return
	}
	log.Printf("media record %s g%d: finalised, %d ms, %d bytes", w.recordingID, w.generation, w.durationMS(), w.bytes)
	w.emitter.FinalEvent(ctx, mc.RecordingReadyBody{Kind: "recording_ready", RecordingID: w.recordingID, DurationMS: w.durationMS(),
		Bytes: w.bytes, ManifestPath: w.prefix + "recording.json"})
}
