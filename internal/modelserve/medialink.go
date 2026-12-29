package modelserve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
)

const MediaLinkUpgrade = "beam-serve-media/1"

const (
	MediaRecordCodec = "codec"

	MediaRecordRTP = "rtp"

	MediaRecordKeyframeSource = "keyframe-source"

	MediaRecordKeyframeResult = "keyframe-result"

	MediaRecordEnd = "end"
)

var mediaRecordBytes = map[string]byte{MediaRecordCodec: 1, MediaRecordRTP: 2, MediaRecordKeyframeSource: 3, MediaRecordKeyframeResult: 4, MediaRecordEnd: 5}

var MediaRecordTypes = []string{MediaRecordCodec, MediaRecordRTP, MediaRecordKeyframeSource, MediaRecordKeyframeResult, MediaRecordEnd}

const (
	MediaLinkDetached       = "detached"
	MediaLinkSourceEnded    = "source_ended"
	MediaLinkSessionStopped = "session_stopped"
	MediaLinkForbidden      = "forbidden"
	MediaLinkError          = "error"
)

var MediaLinkEndReasons = []string{MediaLinkDetached, MediaLinkSourceEnded, MediaLinkSessionStopped, MediaLinkForbidden, MediaLinkError}

const (
	MaxMediaLinkBody = 65535

	MaxMediaLinkJSONBody = 1024

	minRTPPacket = 12
)

type MediaLinkRecord struct {
	Type string

	MimeType, Fmtp string

	RTP []byte

	Reason, Message string
}

type mediaLinkCodecBody struct {
	MimeType string `json:"mimeType"`
	Fmtp     string `json:"fmtp,omitempty"`
}

type mediaLinkEndBody struct {
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

var errMediaLink = errors.New("serve-media/v1")

func mediaLinkInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errMediaLink, fmt.Sprintf(format, args...))
}

func (record MediaLinkRecord) Validate() error {
	switch record.Type {
	case MediaRecordCodec:
		if !contains(MediaCodecs, record.MimeType) {
			return mediaLinkInvalid("a codec is %s", strings.Join(MediaCodecs, " or "))
		}
		if jsLength(record.Fmtp) > MaxMediaFmtpChars {
			return mediaLinkInvalid("fmtp is at most %d characters", MaxMediaFmtpChars)
		}
		if record.RTP != nil || record.Reason != "" || record.Message != "" {
			return mediaLinkInvalid("a codec record carries its codec only")
		}
	case MediaRecordRTP:
		if len(record.RTP) < minRTPPacket || len(record.RTP) > MaxMediaLinkBody || record.RTP[0]>>6 != 2 {
			return mediaLinkInvalid("an rtp record is one RTP version 2 packet of %d to %d bytes", minRTPPacket, MaxMediaLinkBody)
		}
		if record.MimeType != "" || record.Fmtp != "" || record.Reason != "" || record.Message != "" {
			return mediaLinkInvalid("an rtp record carries its packet only")
		}
	case MediaRecordKeyframeSource, MediaRecordKeyframeResult:
		if record.MimeType != "" || record.Fmtp != "" || record.RTP != nil || record.Reason != "" || record.Message != "" {
			return mediaLinkInvalid("a keyframe record has no body")
		}
	case MediaRecordEnd:
		if !contains(MediaLinkEndReasons, record.Reason) {
			return mediaLinkInvalid("an end reason is one of %s", strings.Join(MediaLinkEndReasons, ", "))
		}
		if jsLength(record.Message) > 2000 {
			return mediaLinkInvalid("a message is at most 2000 characters")
		}
		if record.MimeType != "" || record.Fmtp != "" || record.RTP != nil {
			return mediaLinkInvalid("an end record carries its reason and message only")
		}
	default:
		return mediaLinkInvalid("no record type %q", record.Type)
	}
	return nil
}

func marshalMediaLinkJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func AppendMediaLinkRecord(dst []byte, record MediaLinkRecord) ([]byte, error) {
	if err := record.Validate(); err != nil {
		return dst, err
	}
	var body []byte
	switch record.Type {
	case MediaRecordCodec:
		body, _ = marshalMediaLinkJSON(mediaLinkCodecBody{MimeType: record.MimeType, Fmtp: record.Fmtp})
	case MediaRecordRTP:
		body = record.RTP
	case MediaRecordEnd:
		body, _ = marshalMediaLinkJSON(mediaLinkEndBody{Reason: record.Reason, Message: record.Message})
	}
	if (record.Type == MediaRecordCodec || record.Type == MediaRecordEnd) && len(body) > MaxMediaLinkJSONBody {
		return dst, mediaLinkInvalid("a JSON body is at most %d bytes", MaxMediaLinkJSONBody)
	}
	dst = append(dst, mediaRecordBytes[record.Type], byte(len(body)>>8), byte(len(body)))
	return append(dst, body...), nil
}

func EncodeMediaLinkRecord(record MediaLinkRecord) ([]byte, error) {
	return AppendMediaLinkRecord(nil, record)
}

func ReadMediaLinkRecord(reader io.Reader) (MediaLinkRecord, error) {
	var header [3]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return MediaLinkRecord{}, io.ErrUnexpectedEOF
		}
		return MediaLinkRecord{}, err
	}
	if header[0] < 1 || int(header[0]) > len(MediaRecordTypes) {
		return MediaLinkRecord{}, mediaLinkInvalid("unknown record type %d", header[0])
	}
	body := make([]byte, binary.BigEndian.Uint16(header[1:]))
	if _, err := io.ReadFull(reader, body); err != nil {
		if errors.Is(err, io.EOF) {
			return MediaLinkRecord{}, io.ErrUnexpectedEOF
		}
		return MediaLinkRecord{}, err
	}
	return decodeMediaLinkBody(MediaRecordTypes[header[0]-1], body)
}

func DecodeMediaLinkRecord(data []byte) (MediaLinkRecord, error) {
	reader := bytes.NewReader(data)
	record, err := ReadMediaLinkRecord(reader)
	if err != nil {
		return MediaLinkRecord{}, err
	}
	if reader.Len() != 0 {
		return MediaLinkRecord{}, mediaLinkInvalid("%d bytes after the record", reader.Len())
	}
	return record, nil
}

func decodeMediaLinkBody(kind string, body []byte) (MediaLinkRecord, error) {
	record := MediaLinkRecord{Type: kind}
	switch kind {
	case MediaRecordCodec, MediaRecordEnd:
		if len(body) > MaxMediaLinkJSONBody {
			return record, mediaLinkInvalid("a JSON body is at most %d bytes", MaxMediaLinkJSONBody)
		}
		if kind == MediaRecordCodec {
			var value mediaLinkCodecBody
			keys, err := decodeMediaLinkJSON(body, &value, "mimeType")
			if err != nil {
				return record, err
			}
			if _, named := keys["fmtp"]; named && value.Fmtp == "" {
				return record, mediaLinkInvalid("fmtp is absent or not empty")
			}
			record.MimeType, record.Fmtp = value.MimeType, value.Fmtp
		} else {
			var value mediaLinkEndBody
			keys, err := decodeMediaLinkJSON(body, &value, "reason")
			if err != nil {
				return record, err
			}
			if _, named := keys["message"]; named && value.Message == "" {
				return record, mediaLinkInvalid("message is absent or not empty")
			}
			record.Reason, record.Message = value.Reason, value.Message
		}
	case MediaRecordRTP:
		record.RTP = body
	default:
		if len(body) != 0 {
			return record, mediaLinkInvalid("a keyframe record has no body")
		}
	}
	return record, record.Validate()
}

func decodeMediaLinkJSON(body []byte, into any, required string) (map[string]json.RawMessage, error) {
	if err := decodeStrict(body, into); err != nil {
		return nil, mediaLinkInvalid("%v", err)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(body, &keys)
	if _, found := keys[required]; !found {
		return nil, mediaLinkInvalid("%s is required", required)
	}
	return keys, nil
}

func ParseMediaLinkRecordJSON(data []byte) (MediaLinkRecord, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return MediaLinkRecord{}, mediaLinkInvalid("a record is a JSON object: %v", err)
	}
	record := MediaLinkRecord{Type: head.Type}
	present := map[string]json.RawMessage{}
	_ = json.Unmarshal(data, &present)
	switch head.Type {
	case MediaRecordCodec:
		var value struct {
			Type     string  `json:"type"`
			MimeType string  `json:"mimeType"`
			Fmtp     *string `json:"fmtp,omitempty"`
		}
		if err := decodeStrict(data, &value); err != nil {
			return record, mediaLinkInvalid("%v", err)
		}
		if value.Fmtp != nil && *value.Fmtp == "" {
			return record, mediaLinkInvalid("fmtp is absent or not empty")
		}
		record.MimeType = value.MimeType
		if value.Fmtp != nil {
			record.Fmtp = *value.Fmtp
		}
	case MediaRecordRTP:
		var value struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if err := decodeStrict(data, &value); err != nil {
			return record, mediaLinkInvalid("%v", err)
		}
		packet, err := base64.StdEncoding.Strict().DecodeString(value.Data)
		if err != nil {
			return record, mediaLinkInvalid("data is padded base64")
		}
		record.RTP = packet
	case MediaRecordKeyframeSource, MediaRecordKeyframeResult:
		var value struct {
			Type string `json:"type"`
		}
		if err := decodeStrict(data, &value); err != nil {
			return record, mediaLinkInvalid("a keyframe record has no body: %v", err)
		}
	case MediaRecordEnd:
		var value struct {
			Type    string  `json:"type"`
			Reason  string  `json:"reason"`
			Message *string `json:"message,omitempty"`
		}
		if err := decodeStrict(data, &value); err != nil {
			return record, mediaLinkInvalid("%v", err)
		}
		if value.Message != nil && *value.Message == "" {
			return record, mediaLinkInvalid("message is absent or not empty")
		}
		record.Reason = value.Reason
		if value.Message != nil {
			record.Message = *value.Message
		}
	default:
		return record, mediaLinkInvalid("no record type %q", head.Type)
	}
	for _, required := range map[string][]string{MediaRecordCodec: {"mimeType"}, MediaRecordRTP: {"data"}, MediaRecordEnd: {"reason"}}[head.Type] {
		if _, found := present[required]; !found {
			return record, mediaLinkInvalid("%s is required", required)
		}
	}

	if _, err := EncodeMediaLinkRecord(record); err != nil {
		return record, err
	}
	return record, nil
}

const (
	MediaLinkWorker = "worker"

	MediaLinkRelay = "relay"
)

const (
	mediaLinkQueuePackets = 512

	mediaLinkControlQueue = 32

	mediaLinkEndGrace = 2 * time.Second

	mediaLinkBuffer = 64 << 10

	mediaLinkCloseDrain = 2 * time.Second
)

type mediaLinkHalfCloser interface {
	CloseWrite() error
	SetReadDeadline(time.Time) error
}

type MediaLinkOptions struct {
	Side string

	Handle func(MediaLinkRecord)

	OnDrop func()
}

type MediaLink struct {
	conn    io.ReadWriteCloser
	options MediaLinkOptions
	rtp     chan []byte
	control chan []byte
	ending  chan []byte
	done    chan struct{}

	endOnce, closeOnce sync.Once
	dropped            atomic.Int64

	readerDone atomic.Bool

	mu       sync.Mutex
	peerEnd  *MediaLinkRecord
	failure  error
	closedBy string

	sawRecord bool
}

func NewMediaLink(conn io.ReadWriteCloser, options MediaLinkOptions) *MediaLink {
	link := &MediaLink{conn: conn, options: options, rtp: make(chan []byte, mediaLinkQueuePackets),
		control: make(chan []byte, mediaLinkControlQueue), ending: make(chan []byte, 1), done: make(chan struct{})}
	go link.readLoop()
	go link.writeLoop()
	return link
}

func (link *MediaLink) Done() <-chan struct{} { return link.done }

func (link *MediaLink) Dropped() int64 { return link.dropped.Load() }

func (link *MediaLink) CountDropped(count int64) { link.dropped.Add(count) }

func (link *MediaLink) PeerEnd() (MediaLinkRecord, bool) {
	link.mu.Lock()
	defer link.mu.Unlock()
	if link.peerEnd == nil {
		return MediaLinkRecord{}, false
	}
	return *link.peerEnd, true
}

func (link *MediaLink) Failure() error {
	link.mu.Lock()
	defer link.mu.Unlock()
	return link.failure
}

func (link *MediaLink) ClosedLocally() (reason string, closed bool) {
	link.mu.Lock()
	defer link.mu.Unlock()
	return link.closedBy, link.closedBy != ""
}

func (link *MediaLink) SendRTP(packet []byte) bool {
	data, err := EncodeMediaLinkRecord(MediaLinkRecord{Type: MediaRecordRTP, RTP: packet})
	if err != nil {
		return false
	}
	select {
	case <-link.done:
		return false
	default:
	}
	select {
	case link.rtp <- data:
		return true
	default:
		link.dropped.Add(1)
		if link.options.OnDrop != nil {
			link.options.OnDrop()
		}
		return false
	}
}

func (link *MediaLink) Send(record MediaLinkRecord) error {
	switch record.Type {
	case MediaRecordRTP:
		if !link.SendRTP(record.RTP) {
			return errors.New("the RTP packet was dropped")
		}
		return nil
	case MediaRecordEnd:
		link.End(record.Reason, record.Message)
		return nil
	}
	if !link.mayWrite(record.Type) {
		return mediaLinkInvalid("the %s end does not send %s", link.options.Side, record.Type)
	}
	data, err := EncodeMediaLinkRecord(record)
	if err != nil {
		return err
	}
	select {
	case <-link.done:
		return errors.New("the media link is closed")
	default:
	}
	select {
	case link.control <- data:
		return nil
	default:
		if record.Type == MediaRecordCodec {
			return errors.New("the media link's control queue is full")
		}
		return nil
	}
}

func (link *MediaLink) End(reason, message string) {
	link.endOnce.Do(func() {
		if jsLength(message) > 512 {
			message = string([]rune(message)[:512])
		}
		data, err := EncodeMediaLinkRecord(MediaLinkRecord{Type: MediaRecordEnd, Reason: reason, Message: message})
		if err != nil {
			data, _ = EncodeMediaLinkRecord(MediaLinkRecord{Type: MediaRecordEnd, Reason: MediaLinkError})
		}
		link.mu.Lock()
		if link.closedBy == "" {
			link.closedBy = reason
		}
		link.mu.Unlock()
		link.ending <- data
		select {
		case <-link.done:
		case <-time.After(mediaLinkEndGrace):
			link.Close()
		}
	})
}

func (link *MediaLink) Close() {
	link.mu.Lock()
	if link.closedBy == "" {
		link.closedBy = "closed"
	}
	link.mu.Unlock()
	link.shutdown()
}

func (link *MediaLink) shutdown() {
	link.closeOnce.Do(func() {
		close(link.done)
		half, ok := link.conn.(mediaLinkHalfCloser)
		if !ok || link.readerDone.Load() || half.CloseWrite() != nil {
			_ = link.conn.Close()
			return
		}
		_ = half.SetReadDeadline(time.Now().Add(mediaLinkCloseDrain))
		time.AfterFunc(mediaLinkCloseDrain+100*time.Millisecond, func() { _ = link.conn.Close() })
	})
}

func (link *MediaLink) fail(err error) {
	link.mu.Lock()
	if link.failure == nil && link.peerEnd == nil && link.closedBy == "" {
		link.failure = err
	}
	link.mu.Unlock()
}

func (link *MediaLink) mayWrite(kind string) bool {
	switch kind {
	case MediaRecordKeyframeSource:
		return link.options.Side == MediaLinkWorker
	case MediaRecordKeyframeResult:
		return link.options.Side == MediaLinkRelay
	}
	return true
}

func (link *MediaLink) mayRead(kind string) bool {
	switch kind {
	case MediaRecordKeyframeSource:
		return link.options.Side == MediaLinkRelay
	case MediaRecordKeyframeResult:
		return link.options.Side == MediaLinkWorker
	}
	return true
}

func (link *MediaLink) readLoop() {
	reader := bufio.NewReaderSize(link.conn, mediaLinkBuffer)
	defer func() {
		link.readerDone.Store(true)
		link.shutdown()
		_ = link.conn.Close()
	}()

	drain := func() { _, _ = io.Copy(io.Discard, reader) }
	for {
		record, err := ReadMediaLinkRecord(reader)
		if err != nil {
			if errors.Is(err, errMediaLink) {
				link.fail(err)
				go link.End(MediaLinkError, err.Error())
				drain()
				return
			}
			if !errors.Is(err, io.EOF) {
				link.fail(err)
			}
			return
		}
		select {
		case <-link.done:

			drain()
			return
		default:
		}
		switch {
		case !link.mayRead(record.Type):
			err = mediaLinkInvalid("the %s end does not receive %s", link.options.Side, record.Type)
		case link.options.Side == MediaLinkWorker && !link.sawRecord && record.Type != MediaRecordCodec && record.Type != MediaRecordEnd:
			err = mediaLinkInvalid("the relay's first record names the source codec")
		}
		link.sawRecord = true
		if err != nil {
			link.fail(err)
			go link.End(MediaLinkError, err.Error())
			drain()
			return
		}
		if record.Type == MediaRecordEnd {
			link.mu.Lock()
			if link.closedBy == "" && link.failure == nil {
				link.peerEnd = &record
			}
			link.mu.Unlock()
			link.shutdown()
			drain()
			return
		}
		if link.options.Handle != nil {
			link.options.Handle(record)
		}
	}
}

func (link *MediaLink) writeLoop() {
	writer := bufio.NewWriterSize(link.conn, mediaLinkBuffer)
	write := func(data []byte) bool {
		if _, err := writer.Write(data); err != nil {
			link.fail(err)
			link.shutdown()
			return false
		}
		return true
	}
	flush := func() bool {
		if err := writer.Flush(); err != nil {
			link.fail(err)
			link.shutdown()
			return false
		}
		return true
	}
	for {

		var data []byte
		select {
		case data = <-link.control:
		default:
			select {
			case data = <-link.control:
			case data = <-link.rtp:
			default:
				if writer.Buffered() > 0 && !flush() {
					return
				}
				select {
				case <-link.done:
					return
				case data = <-link.control:
				case data = <-link.rtp:
				case end := <-link.ending:
					link.writeEnd(writer, end)
					return
				}
			}
		}
		if !write(data) {
			return
		}
		select {
		case end := <-link.ending:
			link.writeEnd(writer, end)
			return
		default:
		}
	}
}

func (link *MediaLink) writeEnd(writer *bufio.Writer, end []byte) {
	defer link.shutdown()
	for {
		select {
		case data := <-link.control:
			if _, err := writer.Write(data); err != nil {
				return
			}
			continue
		default:
		}
		break
	}
	if _, err := writer.Write(end); err == nil {
		_ = writer.Flush()
	}
}

const mediaLinkInboundPackets = 1024

type LinkMediaRoom struct {
	link *MediaLink

	mu         sync.Mutex
	mimeType   string
	fmtp       string
	codecReady chan struct{}
	sub        *linkSubscription
	keyframes  chan struct{}
}

func NewLinkMediaRoom(conn io.ReadWriteCloser) *LinkMediaRoom {
	room := &LinkMediaRoom{codecReady: make(chan struct{}), keyframes: make(chan struct{}, 1)}
	room.link = NewMediaLink(conn, MediaLinkOptions{Side: MediaLinkWorker, Handle: room.handle, OnDrop: room.askResultKeyframe})
	go func() {
		<-room.link.Done()
		room.mu.Lock()
		if room.sub != nil {
			room.sub.closeLocked()
			room.sub = nil
		}
		room.mu.Unlock()
	}()
	return room
}

func (room *LinkMediaRoom) Link() *MediaLink { return room.link }

func (room *LinkMediaRoom) handle(record MediaLinkRecord) {
	switch record.Type {
	case MediaRecordCodec:
		room.mu.Lock()
		first := room.mimeType == ""
		changed := !first && room.mimeType != record.MimeType
		room.mimeType, room.fmtp = record.MimeType, record.Fmtp
		if first {
			close(room.codecReady)
		}
		if changed && room.sub != nil {

			room.sub.closeLocked()
			room.sub = nil
		}
		room.mu.Unlock()
	case MediaRecordRTP:
		packet := &rtp.Packet{}
		if err := packet.Unmarshal(record.RTP); err != nil {
			room.link.CountDropped(1)
			return
		}
		room.mu.Lock()
		sub := room.sub
		delivered := false
		if sub != nil {
			select {
			case sub.packets <- packet:
				delivered = true
			default:
			}
		}
		room.mu.Unlock()
		if !delivered {
			room.link.CountDropped(1)
		}
	case MediaRecordKeyframeResult:
		room.askResultKeyframe()
	}
}

func (room *LinkMediaRoom) askResultKeyframe() {
	select {
	case room.keyframes <- struct{}{}:
	default:
	}
}

func (room *LinkMediaRoom) Subscribe(ctx context.Context, _ MediaSource) (MediaSubscription, error) {
	select {
	case <-room.codecReady:
	case <-room.link.Done():
		return nil, errors.New("the relay's media link is closed")
	case <-ctx.Done():
		return nil, fmt.Errorf("the relay named no source codec: %w", ctx.Err())
	}
	room.mu.Lock()
	defer room.mu.Unlock()
	select {
	case <-room.link.Done():
		return nil, errors.New("the relay's media link is closed")
	default:
	}
	if room.sub != nil {
		room.sub.closeLocked()
	}
	room.sub = &linkSubscription{room: room, mimeType: room.mimeType, fmtp: room.fmtp, packets: make(chan *rtp.Packet, mediaLinkInboundPackets)}
	return room.sub, nil
}

func (room *LinkMediaRoom) Publish(ctx context.Context, _ MediaTarget, codec string) (MediaPublication, error) {
	if err := room.link.Send(MediaLinkRecord{Type: MediaRecordCodec, MimeType: codec}); err != nil {
		return nil, err
	}
	return &linkPublication{room: room}, nil
}

func (room *LinkMediaRoom) SourceEnd() (reason string, failure *Error, ended bool) {
	select {
	case <-room.link.Done():
	default:
		return "", nil, false
	}
	if end, ok := room.link.PeerEnd(); ok {
		switch end.Reason {
		case MediaLinkDetached:
			return MediaCloseDetached, nil, true
		case MediaLinkSourceEnded:
			return MediaCloseSourceEnded, nil, true
		case MediaLinkSessionStopped:
			return MediaCloseSessionStopped, nil, true
		case MediaLinkForbidden:
			return MediaCloseError, failf(CodeMediaProcessForbidden, false, "the relay may no longer process this source: %s", truncate(end.Message, 512)), true
		default:
			return MediaCloseError, failf(CodeMediaUnavailable, true, "the relay ended the stream: %s", truncate(end.Message, 512)), true
		}
	}
	if err := room.link.Failure(); err != nil && errors.Is(err, errMediaLink) {
		return MediaCloseError, failf(CodeMediaUnavailable, false, "the media link: %v", err), true
	}
	if _, local := room.link.ClosedLocally(); local {
		return MediaCloseSessionStopped, nil, true
	}
	return MediaEndRelayLost, nil, true
}

func (room *LinkMediaRoom) Finish(result map[string]any, err error) {
	if err != nil {
		reason := MediaLinkError
		var coded *Error
		if errors.As(err, &coded) && coded.Code == CodeMediaProcessForbidden {
			reason = MediaLinkForbidden
		}
		room.link.End(reason, err.Error())
		return
	}
	switch reason, _ := result["reason"].(string); reason {
	case MediaCloseDetached:
		room.link.End(MediaLinkDetached, "")
	case MediaCloseSourceEnded:
		room.link.End(MediaLinkSourceEnded, "")
	case MediaEndRelayLost:
		room.link.Close()
	default:
		room.link.End(MediaLinkSessionStopped, "")
	}
}

func (room *LinkMediaRoom) Close() { room.link.Close() }

type linkSubscription struct {
	room     *LinkMediaRoom
	mimeType string
	fmtp     string
	packets  chan *rtp.Packet
	closed   bool
}

func (sub *linkSubscription) Codec() (string, string)     { return sub.mimeType, sub.fmtp }
func (sub *linkSubscription) Packets() <-chan *rtp.Packet { return sub.packets }

func (sub *linkSubscription) RequestKeyframe() {
	_ = sub.room.link.Send(MediaLinkRecord{Type: MediaRecordKeyframeSource})
}

func (sub *linkSubscription) Live(context.Context) bool {
	select {
	case <-sub.room.link.Done():
		return false
	default:
		return true
	}
}

func (sub *linkSubscription) Close() {
	sub.room.mu.Lock()
	defer sub.room.mu.Unlock()
	sub.closeLocked()
	if sub.room.sub == sub {
		sub.room.sub = nil
	}
}

func (sub *linkSubscription) closeLocked() {
	if !sub.closed {
		sub.closed = true
		close(sub.packets)
	}
}

type linkPublication struct {
	room *LinkMediaRoom
}

func (pub *linkPublication) WriteRTP(packet *rtp.Packet) error {
	data, err := packet.Marshal()
	if err != nil {
		return err
	}
	select {
	case <-pub.room.link.Done():
		return errors.New("the relay's media link is closed")
	default:
	}
	pub.room.link.SendRTP(data)
	return nil
}

func (pub *linkPublication) KeyframeRequests() <-chan struct{} { return pub.room.keyframes }
func (pub *linkPublication) Done() <-chan struct{}             { return pub.room.link.Done() }
func (pub *linkPublication) Close()                            {}
