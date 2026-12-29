package modelserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/pion/rtp"
)

type MediaRoom interface {
	Subscribe(ctx context.Context, source MediaSource) (MediaSubscription, error)

	Publish(ctx context.Context, target MediaTarget, codec string) (MediaPublication, error)
}

type mediaSourceEnder interface {
	SourceEnd() (reason string, failure *Error, ended bool)
}

type MediaTarget struct {
	RoomID       string
	ChannelID    string
	AttachmentID string
}

type MediaSubscription interface {
	Codec() (mimeType, fmtp string)

	Packets() <-chan *rtp.Packet

	RequestKeyframe()

	Live(ctx context.Context) bool

	Close()
}

type MediaPublication interface {
	WriteRTP(packet *rtp.Packet) error

	KeyframeRequests() <-chan struct{}

	Done() <-chan struct{}

	Close()
}

const (
	mediaQueueFrames = 16
	mediaQueueAge    = time.Second

	mediaKeyframeInterval = time.Second

	mediaStatsInterval = time.Second
	mediaStatsWindow   = 5 * time.Second

	mediaSubscribeTimeout = time.Minute

	mediaOpenTimeout = 30 * time.Second

	mediaPublishTimeout = 3 * time.Minute

	mediaCloseGrace = 3 * time.Second

	mediaSilence       = 10 * time.Second
	mediaSilenceEnd    = 45 * time.Second
	mediaSilentRejoins = 2

	mediaRejoinAttempts = 3
	mediaRejoinSpacing  = 2 * time.Second

	mediaStopWait = 10 * time.Second

	mediaRateFactor = 1.5

	defaultMediaMaxFPS   = 30
	defaultMediaMaxWidth = 1920

	maxMediaSourcePixels = 3840 * 2160

	mediaFramesDir = "media"
)

const (
	MediaStateSubscribing = "subscribing"
	MediaStateOpening     = "opening"
	MediaStateLive        = "live"
)

var MediaStates = []string{MediaStateSubscribing, MediaStateOpening, MediaStateLive}

const MediaEndRelayLost = "relay_lost"

var MediaEndReasons = []string{MediaCloseDetached, MediaCloseSourceEnded, MediaCloseSessionStopped, MediaEndRelayLost}

type MediaProgress struct {
	AttachmentID string   `json:"attachmentId"`
	State        string   `json:"state,omitempty"`
	FPS          *float64 `json:"fps,omitempty"`
	LatencyMS    *float64 `json:"latencyMs,omitempty"`
	Dropped      *int64   `json:"dropped,omitempty"`
	Frames       *int64   `json:"frames,omitempty"`
	Message      string   `json:"message,omitempty"`

	Relay *MediaRelay `json:"relay,omitempty"`
}

type MediaRelay struct {
	MemberID string `json:"memberId"`
	Name     string `json:"name"`

	Dropped *int64 `json:"dropped,omitempty"`
}

func (relay MediaRelay) Validate() error {
	if !opaqueIDPattern.MatchString(relay.MemberID) || relay.Name == "" || jsLength(relay.Name) > 128 {
		return invalidf("a relay names its memberId and its name (1 to 128 characters)")
	}
	if relay.Dropped != nil && *relay.Dropped < 0 {
		return invalidf("a relay's dropped is at least 0")
	}
	return nil
}

func (progress MediaProgress) Validate() error {
	if !attachmentIDPattern.MatchString(progress.AttachmentID) {
		return invalidf("attachmentId is invalid")
	}
	if progress.State != "" && !contains(MediaStates, progress.State) {
		return invalidf("state %q is not a media state", progress.State)
	}
	if (progress.FPS != nil && (*progress.FPS < 0 || *progress.FPS > 1000)) ||
		(progress.LatencyMS != nil && (*progress.LatencyMS < 0 || *progress.LatencyMS > 3_600_000)) {
		return invalidf("fps is within 0 and 1000, latencyMs within 0 and 3600000")
	}
	if (progress.Dropped != nil && *progress.Dropped < 0) || (progress.Frames != nil && *progress.Frames < 0) {
		return invalidf("dropped and frames are at least 0")
	}
	if jsLength(progress.Message) > 2000 {
		return invalidf("a message is at most 2000 characters")
	}
	if progress.Relay != nil {
		return progress.Relay.Validate()
	}
	return nil
}

type MediaAttachResult struct {
	AttachmentID string `json:"attachmentId"`
	Reason       string `json:"reason"`
	Frames       *int64 `json:"frames,omitempty"`
	Dropped      *int64 `json:"dropped,omitempty"`
}

func (result MediaAttachResult) Validate() error {
	if !attachmentIDPattern.MatchString(result.AttachmentID) || !contains(MediaEndReasons, result.Reason) {
		return invalidf("attachmentId or reason is invalid")
	}
	if (result.Frames != nil && *result.Frames < 0) || (result.Dropped != nil && *result.Dropped < 0) {
		return invalidf("frames and dropped are at least 0")
	}
	return nil
}

type mediaAttachment struct {
	id string

	stop chan string
	done chan struct{}
}

func (attachment *mediaAttachment) end(reason string) {
	select {
	case attachment.stop <- reason:
	default:
	}
	select {
	case <-attachment.done:
	case <-time.After(mediaStopWait):
	}
}

func (m *Manager) MediaAttach(ctx context.Context, request MediaAttachRequest, auth Authorization, progress func(map[string]any)) (map[string]any, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if auth.Media == nil {
		return nil, failf(CodeMediaUnavailable, false, "this agent does not reach room media for this session")
	}
	m.mu.Lock()
	svc := m.services[request.ServiceID]
	switch {
	case svc == nil || svc.scope != auth.Scope || svc.state != "ready" || svc.sessionEnded():
		m.mu.Unlock()
		if svc != nil && svc.scope == auth.Scope && svc.state == "starting" {
			return nil, failf(CodeBusy, true, "the service %s is still loading", request.ServiceID)
		}
		return nil, failf(CodeNotFound, false, "no running service %s on this agent", request.ServiceID)
	case svc.request.Runtime == "host" && !auth.Host:
		m.mu.Unlock()
		return nil, failf(CodeForbidden, false, "this agent is not granted host.run")
	case svc.media != nil:
		m.mu.Unlock()
		return nil, failf(CodeBusy, false, "the service %s already processes a live stream (%s)", request.ServiceID, svc.media.id)
	}
	operation, declared := svc.request.Program.Predict.Operation(request.Operation)
	if !declared || !contains(svc.operations, request.Operation) {
		m.mu.Unlock()
		return nil, failf(CodeOperationUnknown, false, "the program serves no operation %q", request.Operation)
	}
	if operation.Mode != ModeMedia {
		m.mu.Unlock()
		return nil, failf(CodeModeUnavailable, false, "operation %q is a %s operation, not media", request.Operation, operation.Mode)
	}
	attachment := &mediaAttachment{id: request.AttachmentID, stop: make(chan string, 1), done: make(chan struct{})}
	svc.media, svc.lastUsed = attachment, m.now()
	session, work := svc.session, svc.work
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if svc.media == attachment {
			svc.media = nil
		}
		svc.lastUsed = m.now()
		m.mu.Unlock()
		close(attachment.done)
	}()
	run := &mediaRun{m: m, svc: svc, session: session, request: request, room: auth.Media, attachment: attachment,
		emit: progress, sentArrivals: map[int64]time.Time{}, queue: make(chan *mediaFrame, mediaQueueFrames),
		endCh: make(chan struct{}), closedCh: make(chan struct{}), finished: make(chan struct{}), producerWaitKey: true}
	run.maxFPS, run.maxWidth, run.maxHeight = mediaBounds(operation)
	dir := filepath.Join(work, mediaFramesDir, request.AttachmentID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, failf(CodeRuntimeUnavailable, true, "the attachment's frames folder: %v", err)
	}
	defer os.RemoveAll(dir)

	carrier, err := openFrameCarrier(dir)
	if err != nil {
		return nil, failf(CodeRuntimeUnavailable, true, "the attachment's frames folder: %v", err)
	}
	defer carrier.close()
	run.carrier = carrier
	run.programDir = realPath(dir)
	if svc.request.Runtime == "container" {
		if err := m.containerUser.handOver(filepath.Join(work, mediaFramesDir), dir); err != nil {
			return nil, failf(CodeRuntimeUnavailable, true, "hand the frames folder to the container user: %v", err)
		}
		run.carrier.owner = m.containerUser
		run.programDir = "/workspace/" + mediaFramesDir + "/" + request.AttachmentID
	}
	return run.run(ctx)
}

func (m *Manager) MediaDetach(request MediaDetachRequest, auth Authorization) (map[string]any, error) {
	m.mu.Lock()
	svc := m.services[request.ServiceID]
	var attachment *mediaAttachment
	if svc != nil && svc.scope == auth.Scope && svc.media != nil && svc.media.id == request.AttachmentID {
		attachment = svc.media
	}
	m.mu.Unlock()
	if attachment == nil {
		return nil, failf(CodeNotFound, false, "no live view %s on service %s", request.AttachmentID, request.ServiceID)
	}
	attachment.end(MediaCloseDetached)
	return map[string]any{"serviceId": request.ServiceID, "attachmentId": request.AttachmentID, "state": "detached"}, nil
}

func (m *Manager) endMedia(svc *service, stopReason string) {
	m.mu.Lock()
	attachment := svc.media
	m.mu.Unlock()
	if attachment == nil {
		return
	}
	reason := MediaCloseSessionStopped
	if stopReason == "lease_expired" {
		reason = MediaCloseLeaseLost
	}
	attachment.end(reason)
}

func mediaBounds(operation Operation) (fps, width, height int) {
	fps, width = defaultMediaMaxFPS, defaultMediaMaxWidth
	declared := map[string]bool{}
	for _, schema := range []json.RawMessage{operation.Input, operation.Output} {
		fields, err := SchemaFields(schema)
		if err != nil {
			continue
		}
		for _, field := range fields {
			if field.Field != "" || field.Media == nil {
				continue
			}
			tighten := func(name string, value *int, into *int) {
				if value == nil {
					return
				}
				if !declared[name] || *value < *into {
					*into = *value
				}
				declared[name] = true
			}
			tighten("fps", field.Media.MaxFPS, &fps)
			tighten("width", field.Media.MaxWidth, &width)
			tighten("height", field.Media.MaxHeight, &height)
		}
	}
	return fps, width, height
}

type mediaEnd struct {
	reason string
	err    *Error
}

type mediaSample struct {
	at      time.Time
	latency float64
}

type mediaRun struct {
	m          *Manager
	svc        *service
	session    *session
	request    MediaAttachRequest
	room       MediaRoom
	attachment *mediaAttachment
	emit       func(map[string]any)

	maxFPS, maxWidth, maxHeight int
	carrier                     frameCarrier
	programDir                  string
	events                      chan any
	queue                       chan *mediaFrame
	inCodec, outCodec           string
	packetizer                  *framePacketizer

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	state    string
	sub      MediaSubscription
	pub      MediaPublication
	ending   *mediaEnd
	endCh    chan struct{}
	closed   *MediaClosedFrame
	closedCh chan struct{}
	finished chan struct{}

	agentDropped, programDropped, frames int64
	sentArrivals                         map[int64]time.Time
	lastSent                             int64
	samples                              []mediaSample
	outTimes                             []time.Time
	firstOut                             time.Time
	lastKeyAsk, lastKeyRelay             time.Time
	producerWaitKey, feedWaitKey         bool
	outStarted                           bool
	outWidth, outHeight                  int
}

func (r *mediaRun) run(parent context.Context) (map[string]any, error) {
	r.ctx, r.cancel = context.WithCancel(context.Background())
	defer r.cancel()
	id := r.request.AttachmentID

	go func() {
		select {
		case reason := <-r.attachment.stop:
			r.end(reason, nil)
		case <-parent.Done():
			r.end(MediaCloseSessionStopped, nil)
		case <-r.session.done:
			failure := r.session.failureNow()
			if failure == nil {
				failure = failf(CodeProgramFailed, true, "the program exited")
			}
			r.end(MediaCloseError, failure)
		case <-r.endCh:
		}
	}()

	r.setState(MediaStateSubscribing)
	sub, err := r.subscribe()
	if err != nil {
		if !r.endedByRoom() {
			r.end(MediaCloseError, codeOf(err, CodeMediaUnavailable))
		}
		return r.finish(false)
	}
	r.mu.Lock()
	r.sub = sub
	r.mu.Unlock()
	mime, fmtp := sub.Codec()
	r.inCodec = CanonicalCodec(mime)
	if r.inCodec == "" {
		r.end(MediaCloseError, failf(CodeMediaUnavailable, false, "the source sends %s: VP8 or H.264 is needed", mime))
		return r.finish(false)
	}

	r.setState(MediaStateOpening)
	r.events = r.session.openMedia(id)
	defer r.session.closeMedia(id)
	open := MediaOpenFrame{Type: FrameMediaOpen, AttachmentID: id, Operation: r.request.Operation,
		Input: MediaInput{Kind: "video", Codec: r.inCodec, Fmtp: fmtp}, Output: MediaOutputOffer{Codecs: MediaOutputCodecs},
		MaxFPS: r.maxFPS, MaxWidth: r.maxWidth, Frames: MediaFramesDir{Dir: r.programDir}}
	if r.maxHeight > 0 {
		open.MaxHeight = &r.maxHeight
	}
	if !mediaFmtp(fmtp) {
		open.Input.Fmtp = ""
	}
	if err := r.session.send(open); err != nil {
		r.end(MediaCloseError, codeOf(err, CodeProgramFailed))
		return r.finish(false)
	}
	opened, err := r.awaitOpened()
	if err != nil {
		r.end(MediaCloseError, codeOf(err, CodeMediaUnavailable))
		return r.finish(true)
	}
	r.outCodec = opened.Output.Codec
	if !contains(MediaOutputCodecs, r.outCodec) {
		r.end(MediaCloseError, failf(CodeMediaUnavailable, false, "the program picked %s, which the result track does not send", r.outCodec))
		return r.finish(true)
	}
	if r.packetizer, err = newFramePacketizer(r.outCodec); err != nil {
		r.end(MediaCloseError, failf(CodeMediaUnavailable, false, "%v", err))
		return r.finish(true)
	}
	pub, err := r.publish()
	if err != nil {
		if r.ended() {
			return r.finish(true)
		}
		r.end(MediaCloseError, codeOf(err, CodeMediaUnavailable))
		return r.finish(true)
	}
	r.mu.Lock()
	r.pub = pub
	r.mu.Unlock()

	r.drainPackets(sub)
	r.wg.Add(5)
	go r.sourceLoop()
	go r.feedLoop()
	go r.programLoop()
	go r.keyframeLoop()
	go r.statsLoop()
	go func() {
		select {
		case <-pub.Done():
			if !r.endedByRoom() {
				r.end(MediaCloseError, failf(CodeMediaUnavailable, true, "the result track could not be kept on the room's Workers"))
			}
		case <-r.endCh:
		}
	}()
	<-r.endCh
	return r.finish(true)
}

func (r *mediaRun) subscribe() (MediaSubscription, error) {
	ctx, cancel := context.WithTimeout(r.ctx, mediaSubscribeTimeout)
	defer cancel()
	go func() {
		select {
		case <-r.endCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	sub, err := r.room.Subscribe(ctx, r.request.Source)
	if err != nil {
		if r.ended() {
			return nil, errors.New("ended")
		}
		return nil, failf(CodeMediaUnavailable, true, "the source stream %s: %v", r.request.Source.StreamID, err)
	}
	return sub, nil
}

func (r *mediaRun) awaitOpened() (*MediaOpenedFrame, error) {
	timer := time.NewTimer(mediaOpenTimeout)
	defer timer.Stop()
	for {
		select {
		case event := <-r.events:
			switch frame := event.(type) {
			case *MediaOpenedFrame:
				return frame, nil
			case *ErrorFrame:
				return nil, programMediaError(frame)
			}
		case <-timer.C:
			return nil, failf(CodeProgramFailed, true, "the program did not open the stream within %s", mediaOpenTimeout)
		case <-r.endCh:
			return nil, errors.New("ended")
		}
	}
}

func (r *mediaRun) publish() (MediaPublication, error) {
	ctx, cancel := context.WithTimeout(r.ctx, mediaPublishTimeout)
	defer cancel()
	go func() {
		select {
		case <-r.endCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	pub, err := r.room.Publish(ctx, MediaTarget{RoomID: r.request.Source.RoomID, ChannelID: r.request.Result.ChannelID,
		AttachmentID: r.request.AttachmentID}, r.outCodec)
	if err != nil {
		return nil, failf(CodeMediaUnavailable, true, "the result channel %s: %v", r.request.Result.ChannelID, err)
	}
	return pub, nil
}

func programMediaError(frame *ErrorFrame) *Error {
	code := CodeProgramFailed
	if frame.Code == "unsupported_media" || frame.Code == "input_invalid" {
		code = CodeMediaUnavailable
	}
	return failf(code, false, "%s: %s", frame.Code, truncate(frame.Message, 2000))
}

func (r *mediaRun) end(reason string, err *Error) {
	r.mu.Lock()
	if r.ending != nil {
		r.mu.Unlock()
		return
	}
	r.ending = &mediaEnd{reason: reason, err: err}
	r.mu.Unlock()
	close(r.endCh)
	if err != nil {
		r.m.logf("model service %s: live view %s failed: %s", r.svc.id, r.request.AttachmentID, err.Message)
	}
}

func (r *mediaRun) ended() bool {
	select {
	case <-r.endCh:
		return true
	default:
		return false
	}
}

func (r *mediaRun) finish(opened bool) (map[string]any, error) {
	r.cancel()
	r.mu.Lock()
	ending, pub := r.ending, r.pub
	r.mu.Unlock()
	if opened && !r.session.ended() {
		if pub == nil && r.events != nil {

			r.wg.Add(1)
			go r.programLoop()
		}

		programReason := ending.reason
		if programReason == MediaEndRelayLost {
			programReason = MediaCloseSourceEnded
		}
		if err := r.session.send(MediaCloseFrame{Type: FrameMediaClose, AttachmentID: r.request.AttachmentID, Reason: programReason}); err == nil {
			select {
			case <-r.closedCh:
			case <-time.After(mediaCloseGrace):
			case <-r.session.done:
			}
		}
	}
	close(r.finished)
	waited := make(chan struct{})
	go func() { r.wg.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(mediaStopWait):
	}
	if pub != nil {
		pub.Close()
	}
	if sub := r.currentSub(); sub != nil {
		sub.Close()
	}
	frames, dropped := r.counters()
	r.mu.Lock()
	agentDropped := r.agentDropped
	r.mu.Unlock()
	r.m.logf("model service %s: live view %s ended (%s): %d frames, %d dropped (%d by the agent, %d by the program)", r.svc.id, r.request.AttachmentID,
		ending.reason, frames, dropped, agentDropped, dropped-agentDropped)
	if ending.err != nil {
		return nil, ending.err
	}
	reason := ending.reason
	if reason == MediaCloseLeaseLost || reason == MediaCloseError {
		reason = MediaCloseSessionStopped
	}
	return map[string]any{"attachmentId": r.request.AttachmentID, "reason": reason, "frames": frames, "dropped": dropped}, nil
}

func (r *mediaRun) currentSub() MediaSubscription {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sub
}

func (r *mediaRun) counters() (frames, dropped int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frames, r.agentDropped + r.programDropped
}

func (r *mediaRun) setState(state string) {
	r.mu.Lock()
	r.state = state
	r.mu.Unlock()
	r.sendProgress()
}

func (r *mediaRun) sendProgress() {
	if r.emit == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	value := map[string]any{"attachmentId": r.request.AttachmentID, "state": r.state}
	if r.state == MediaStateLive {
		cutoff := now.Add(-mediaStatsWindow)
		kept := r.samples[:0]
		latencies := []float64{}
		for _, sample := range r.samples {
			if sample.at.After(cutoff) {
				kept = append(kept, sample)
				if sample.latency >= 0 {
					latencies = append(latencies, sample.latency)
				}
			}
		}
		r.samples = kept
		window := min(mediaStatsWindow, now.Sub(r.firstOut))
		if window < time.Second {
			window = time.Second
		}
		value["fps"] = math.Round(float64(len(kept))/window.Seconds()*10) / 10
		if len(latencies) > 0 {
			sort.Float64s(latencies)
			value["latencyMs"] = math.Round(latencies[len(latencies)/2]*10) / 10
		}
		value["dropped"] = r.agentDropped + r.programDropped
		value["frames"] = r.frames
	}
	r.mu.Unlock()
	r.emit(value)
}

func (r *mediaRun) drainPackets(sub MediaSubscription) {
	for {
		select {
		case _, ok := <-sub.Packets():
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func (r *mediaRun) askSourceKeyframe() {
	r.mu.Lock()
	now := time.Now()
	if now.Sub(r.lastKeyAsk) < mediaKeyframeInterval {
		r.mu.Unlock()
		return
	}
	r.lastKeyAsk = now
	sub := r.sub
	r.mu.Unlock()
	if sub != nil {
		sub.RequestKeyframe()
	}
}

func (r *mediaRun) drop(count int64) {
	if count <= 0 {
		return
	}
	r.mu.Lock()
	r.agentDropped += count
	r.mu.Unlock()
}

func (r *mediaRun) sourceLoop() {
	defer r.wg.Done()
	assembler, _ := newFrameAssembler(r.inCodec)
	sub := r.currentSub()
	packets := sub.Packets()
	lastPacket, silentRejoins := time.Now(), 0
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastLiveCheck := time.Time{}
	r.askSourceKeyframe()
	for {
		select {
		case <-r.endCh:
			return
		case packet, ok := <-packets:
			if !ok {
				if !r.rejoin(assembler) {
					return
				}
				packets, lastPacket = r.currentSub().Packets(), time.Now()
				continue
			}
			now := time.Now()
			lastPacket, silentRejoins = now, 0
			before := assembler.dropped
			frame := assembler.push(packet, now)
			r.drop(assembler.dropped - before)
			if assembler.keyNeeded {
				assembler.keyNeeded = false
				r.askSourceKeyframe()
			}
			if frame != nil {
				r.offer(frame)
			}
		case now := <-ticker.C:
			silent := now.Sub(lastPacket)
			if silent < mediaSilence {
				continue
			}
			if now.Sub(lastLiveCheck) >= 5*time.Second {
				lastLiveCheck = now
				checkCtx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
				live := r.currentSub().Live(checkCtx)
				cancel()
				if !live && r.ctx.Err() == nil {
					r.endSource()
					return
				}
			}
			if silent >= mediaSilenceEnd {
				if silentRejoins >= mediaSilentRejoins {
					r.end(MediaCloseSourceEnded, nil)
					return
				}
				silentRejoins++
				if !r.rejoin(assembler) {
					return
				}
				packets, lastPacket = r.currentSub().Packets(), time.Now()
			}
		}
	}
}

func (r *mediaRun) rejoin(assembler *frameAssembler) bool {
	if r.ended() {
		return false
	}
	r.mu.Lock()
	old := r.sub
	r.mu.Unlock()
	old.Close()
	if r.endedByRoom() {
		return false
	}
	for attempt := 0; attempt < mediaRejoinAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-r.endCh:
				return false
			case <-time.After(mediaRejoinSpacing):
			}
		}
		ctx, cancel := context.WithTimeout(r.ctx, 20*time.Second)
		sub, err := r.room.Subscribe(ctx, r.request.Source)
		cancel()
		if r.ended() {
			if sub != nil {
				sub.Close()
			}
			return false
		}
		if err != nil {
			r.m.logf("model service %s: live view %s: the source stream again: %v", r.svc.id, r.request.AttachmentID, err)
			continue
		}
		if mime, _ := sub.Codec(); CanonicalCodec(mime) != r.inCodec {
			sub.Close()
			r.end(MediaCloseSourceEnded, nil)
			return false
		}
		r.mu.Lock()
		r.sub, r.producerWaitKey = sub, true
		r.lastKeyAsk = time.Time{}
		r.mu.Unlock()
		assembler.restart()
		r.askSourceKeyframe()
		return true
	}
	r.endSource()
	return false
}

func (r *mediaRun) endedByRoom() bool {
	ender, ok := r.room.(mediaSourceEnder)
	if !ok {
		return false
	}
	reason, failure, ended := ender.SourceEnd()
	if !ended {
		return false
	}
	r.end(reason, failure)
	return true
}

func (r *mediaRun) endSource() {
	if !r.endedByRoom() {
		r.end(MediaCloseSourceEnded, nil)
	}
}

func (r *mediaRun) offer(frame *mediaFrame) {
	if frame.key {
		if width, height, ok := frameDimensions(r.inCodec, frame.data); ok && width*height > maxMediaSourcePixels {
			r.end(MediaCloseError, failf(CodeMediaUnavailable, false, "the source is %dx%d, over the %d pixels a live view takes (3840x2160)", width, height, maxMediaSourcePixels))
			return
		}
	}
	r.mu.Lock()
	if r.producerWaitKey && !frame.key {
		r.agentDropped++
		r.mu.Unlock()
		r.askSourceKeyframe()
		return
	}
	r.producerWaitKey = false
	r.mu.Unlock()
	select {
	case r.queue <- frame:
	default:
		r.mu.Lock()
		r.agentDropped++
		r.producerWaitKey = true
		r.mu.Unlock()
		r.askSourceKeyframe()
	}
}

func (r *mediaRun) feedLoop() {
	defer r.wg.Done()
	for {
		select {
		case <-r.endCh:
			return
		case frame := <-r.queue:
			now := time.Now()
			r.mu.Lock()
			if now.Sub(frame.arrived) > mediaQueueAge {

				r.agentDropped++
				r.feedWaitKey = true
				r.mu.Unlock()
				r.askSourceKeyframe()
				continue
			}
			if r.feedWaitKey && !frame.key {
				r.agentDropped++
				r.mu.Unlock()
				continue
			}
			r.feedWaitKey = false
			r.lastSent++
			seq := r.lastSent
			r.sentArrivals[seq] = frame.arrived
			if len(r.sentArrivals) > 1024 {
				for old := range r.sentArrivals {
					if old < seq-512 {
						delete(r.sentArrivals, old)
					}
				}
			}
			r.mu.Unlock()
			data, path, err := r.carrier.put("in-"+strconv.FormatInt(seq, 10)+".bin", frame.data)
			if err != nil {
				r.end(MediaCloseError, failf(CodeMediaUnavailable, false, "a source frame: %v", err))
				return
			}
			if err := r.session.send(MediaFrameFrame{Type: FrameMediaFrame, AttachmentID: r.request.AttachmentID, Seq: seq,
				TS: int64(frame.timestamp), Key: frame.key, Data: data, Path: path}); err != nil {
				if !r.session.ended() {
					r.end(MediaCloseError, codeOf(err, CodeProgramFailed))
				}
				return
			}
		}
	}
}

func (r *mediaRun) programLoop() {
	defer r.wg.Done()
	finished := r.finished
	for {
		select {
		case <-finished:
			return
		case event := <-r.events:
			switch frame := event.(type) {
			case *MediaOutFrame:
				r.handleOut(frame)
			case *MediaKeyframeFrame:
				r.askSourceKeyframe()
			case *MediaStatsFrame:
				r.mu.Lock()
				r.programDropped = frame.Dropped
				r.mu.Unlock()
			case *MediaClosedFrame:
				r.mu.Lock()
				if r.closed == nil {
					r.closed = frame
					r.programDropped = frame.Dropped
					close(r.closedCh)
				}
				r.mu.Unlock()
			case *ErrorFrame:
				r.end(MediaCloseError, programMediaError(frame))
			}
		}
	}
}

func (r *mediaRun) handleOut(frame *MediaOutFrame) {
	data, err := r.carrier.take(frame.Data, frame.Path)
	if r.ended() {
		return
	}
	fail := func(format string, args ...any) {
		r.end(MediaCloseError, failf(CodeMediaUnavailable, false, "the program's result frame %d: %s", frame.Seq, fmt.Sprintf(format, args...)))
	}
	if err != nil {
		fail("%v", err)
		return
	}
	now := time.Now()
	r.mu.Lock()
	lastSent := r.lastSent
	r.mu.Unlock()
	if frame.Seq < 1 || frame.Seq > lastSent {
		fail("made from a frame it was never sent")
		return
	}
	if err := checkEncodedFrame(r.outCodec, data); err != nil {
		fail("not %s: %v", r.outCodec, err)
		return
	}
	key := isKeyframe(r.outCodec, data)
	if frame.Key && !key {
		fail("marked as a keyframe, which it is not")
		return
	}
	if key {
		width, height, ok := frameDimensions(r.outCodec, data)
		switch {
		case ok:
			r.outWidth, r.outHeight = width, height
		case r.outWidth == 0:
			fail("a keyframe without its size (an H.264 keyframe carries its SPS)")
			return
		}
		if r.outWidth > r.maxWidth || (r.maxHeight > 0 && r.outHeight > r.maxHeight) || r.outHeight > 7680 {
			fail("%dx%d, over the operation's bounds (maxWidth %d, maxHeight %d)", r.outWidth, r.outHeight, r.maxWidth, r.maxHeight)
			return
		}
	}
	if !r.outStarted {
		if !key {

			return
		}
		r.outStarted = true
	}
	r.mu.Lock()
	cutoff := now.Add(-mediaStatsWindow)
	kept := r.outTimes[:0]
	for _, at := range r.outTimes {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	r.outTimes = append(kept, now)
	firstOut := r.firstOut
	if firstOut.IsZero() {
		r.firstOut, firstOut = now, now
	}
	tooFast := now.Sub(firstOut) >= mediaStatsWindow && float64(len(r.outTimes)) > mediaRateFactor*float64(r.maxFPS)*mediaStatsWindow.Seconds()
	r.mu.Unlock()
	if tooFast {
		fail("the program sends more than %.0f frames per second (maxFps %d)", mediaRateFactor*float64(r.maxFPS), r.maxFPS)
		return
	}
	r.mu.Lock()
	pub := r.pub
	r.mu.Unlock()
	for _, packet := range r.packetizer.packetize(data, uint32(frame.TS)) {
		_ = pub.WriteRTP(packet)
	}
	sent := time.Now()
	r.mu.Lock()
	latency := -1.0
	if arrived, ok := r.sentArrivals[frame.Seq]; ok {
		latency = float64(sent.Sub(arrived).Microseconds()) / 1000
	}
	for seq := range r.sentArrivals {
		if seq <= frame.Seq {
			delete(r.sentArrivals, seq)
		}
	}
	r.samples = append(r.samples, mediaSample{at: sent, latency: latency})
	r.frames++
	live := r.state != MediaStateLive
	if live {
		r.state = MediaStateLive
	}
	r.mu.Unlock()
	if live {
		r.sendProgress()
	}
}

func (r *mediaRun) keyframeLoop() {
	defer r.wg.Done()
	r.mu.Lock()
	pub := r.pub
	r.mu.Unlock()
	pending := false
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-r.endCh:
			return
		case <-pub.KeyframeRequests():
			pending = true
		case <-timer.C:
		}
		if !pending {
			continue
		}
		r.mu.Lock()
		wait := mediaKeyframeInterval - time.Since(r.lastKeyRelay)
		if wait > 0 {
			r.mu.Unlock()
			timer.Reset(wait)
			continue
		}
		r.lastKeyRelay = time.Now()
		r.mu.Unlock()
		pending = false
		_ = r.session.send(MediaKeyframeFrame{Type: FrameMediaKeyframe, AttachmentID: r.request.AttachmentID})
	}
}

func (r *mediaRun) statsLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(mediaStatsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.endCh:
			return
		case <-ticker.C:
			r.m.mu.Lock()
			r.svc.lastUsed = r.m.now()
			r.m.mu.Unlock()
			r.sendProgress()
		}
	}
}
