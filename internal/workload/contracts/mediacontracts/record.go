package mediacontracts

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
)

const RecordingKeyInfo = "beam-media-recording-key/v1"

const RecordingBaseKeyBytes = 16

var RecordingKeyIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

const (
	SealedKeysMaxEpochs = 4096
	SealedKeysPerEpoch  = 4
)

var ErrRecordingKey = errors.New("mediacontracts: invalid recording key or sealed key")

func RecordingKeyID(publicKey []byte) string {
	digest := sha256.Sum256(publicKey)
	return hex.EncodeToString(digest[:8])
}

func RecordingKeyAAD(sessionID string, epoch uint64, keyID string) ([]byte, error) {
	if !RecordingKeyIDPattern.MatchString(keyID) {
		return nil, ErrRecordingKey
	}
	id, _ := hex.DecodeString(keyID)
	aad := make([]byte, 0, len(sessionID)+1+8+8)
	aad = append(aad, sessionID...)
	aad = append(aad, 0)
	aad = binary.BigEndian.AppendUint64(aad, epoch)
	return append(aad, id...), nil
}

func SealRecordingKey(recordingKey []byte, sessionID string, epoch uint64, baseKey []byte) (enc, ciphertext []byte, err error) {
	return sealRecordingKey(nil, recordingKey, sessionID, epoch, baseKey)
}

func SealRecordingKeyDeterministic(ephemeral, recordingKey []byte, sessionID string, epoch uint64, baseKey []byte) (enc, ciphertext []byte, err error) {
	return sealRecordingKey(ephemeral, recordingKey, sessionID, epoch, baseKey)
}

func sealRecordingKey(ephemeral, recordingKey []byte, sessionID string, epoch uint64, baseKey []byte) ([]byte, []byte, error) {
	if len(baseKey) != RecordingBaseKeyBytes || len(recordingKey) != 32 {
		return nil, nil, ErrRecordingKey
	}
	aad, err := RecordingKeyAAD(sessionID, epoch, RecordingKeyID(recordingKey))
	if err != nil {
		return nil, nil, err
	}
	var sealed []byte
	if ephemeral == nil {
		sealed, err = HPKESeal(recordingKey, []byte(RecordingKeyInfo), aad, baseKey)
	} else {
		sealed, err = HPKESealDeterministic(ephemeral, recordingKey, []byte(RecordingKeyInfo), aad, baseKey)
	}
	if err != nil {
		return nil, nil, err
	}
	return sealed[:HPKEEncBytes], sealed[HPKEEncBytes:], nil
}

func OpenRecordingKey(privateKey []byte, sessionID string, epoch uint64, keyID string, enc, ciphertext []byte) ([]byte, error) {
	aad, err := RecordingKeyAAD(sessionID, epoch, keyID)
	if err != nil {
		return nil, err
	}
	opened, err := HPKEOpen(privateKey, []byte(RecordingKeyInfo), aad, append(append([]byte{}, enc...), ciphertext...))
	if err != nil {
		return nil, ErrHPKEOpen
	}
	if len(opened) != RecordingBaseKeyBytes {
		return nil, ErrHPKEOpen
	}
	return opened, nil
}

type JoinRecordingKey struct {
	PublicKey      string `json:"public_key"`
	RecordingKeyID string `json:"recording_key_id"`
	URL            string `json:"url"`
}

type SealedKey struct {
	Epoch      int64  `json:"epoch"`
	Enc        string `json:"enc"`
	Ciphertext string `json:"ciphertext"`
}

type JoinRecord struct {
	Edges          []JoinEndpoint `json:"edges"`
	ManifestKeys   []ManifestKey  `json:"manifest_keys"`
	Generations    int64          `json:"generations"`
	RecordingKeyID string         `json:"recording_key_id"`
	SealedKeys     []SealedKey    `json:"sealed_keys"`
}

type RecordingKeyPost struct {
	SessionID      string `json:"session_id"`
	Epoch          int64  `json:"epoch"`
	RecordingKeyID string `json:"recording_key_id"`
	Enc            string `json:"enc"`
	Ciphertext     string `json:"ciphertext"`
}

func valid32(value string) bool {
	decoded, err := DecodeB64URL(value)
	return publicKeyPattern.MatchString(value) && err == nil && len(decoded) == 32
}

func ValidX25519Key(value string) bool { return valid32(value) }

func validSealedKey(key SealedKey) bool {
	return key.Epoch >= 0 && key.Epoch <= maxSafe && valid32(key.Enc) && valid32(key.Ciphertext)
}

func ValidateRecordingKeyPost(post RecordingKeyPost) error {
	if !mediaSessionIDPattern.MatchString(post.SessionID) || !RecordingKeyIDPattern.MatchString(post.RecordingKeyID) ||
		!validSealedKey(SealedKey{Epoch: post.Epoch, Enc: post.Enc, Ciphertext: post.Ciphertext}) {
		return ErrRecordingKey
	}
	return nil
}

var ErrJoinRecord = errors.New("mediacontracts: invalid recording_key or record")

func ValidateJoinRecord(join JoinResponse) error {
	if key := join.RecordingKey; key != nil {
		if !valid32(key.PublicKey) || !RecordingKeyIDPattern.MatchString(key.RecordingKeyID) || !httpsURL(key.URL) ||
			join.DeliveryProfile == DeliveryVOD || join.Role == RoleSubscribe {
			return ErrJoinRecord
		}
	}
	record := join.Record
	if record == nil {
		return nil
	}
	if join.DeliveryProfile != DeliveryVOD || join.RTC != nil || join.HLS != nil || len(record.Edges) > 8 ||
		len(record.ManifestKeys) > RecordingMaxGenerations || record.Generations < 1 || record.Generations > RecordingMaxGenerations ||
		!RecordingKeyIDPattern.MatchString(record.RecordingKeyID) || len(record.SealedKeys) > SealedKeysMaxEpochs*SealedKeysPerEpoch {
		return ErrJoinRecord
	}
	previous := int64(0)
	for _, key := range record.ManifestKeys {
		if key.Generation == nil || *key.Generation < 1 || *key.Generation > record.Generations || *key.Generation <= previous {
			return ErrJoinRecord
		}
		previous = *key.Generation
	}
	for _, key := range record.SealedKeys {
		if !validSealedKey(key) {
			return ErrJoinRecord
		}
	}
	return nil
}

const SFrameChunkSchema = "beam-sframe-chunk/v1"

var SFrameChunkMagic = []byte("BSF1")

const (
	SFrameChunkRecordHeaderBytes = 18
	SFrameChunkCloseBytes        = 4_194_304
	SFrameChunkMaxMS             = 10_000
	SFrameChunkMaxFrameBytes     = 1_048_576
)

const (
	SFrameChunkFlagKeyFrame      = 0x01
	SFrameChunkFlagDiscontinuity = 0x02
	sframeChunkFlagsKnown        = SFrameChunkFlagKeyFrame | SFrameChunkFlagDiscontinuity
)

var ErrSFrameChunk = errors.New("mediacontracts: invalid beam-sframe-chunk/v1")

type SFrameChunkRecord struct {
	AtUS         uint64
	RTPTimestamp uint32
	Layer        uint8
	Flags        uint8
	Frame        []byte
}

func EncodeSFrameChunk(records []SFrameChunkRecord) []byte {
	size := len(SFrameChunkMagic)
	for _, record := range records {
		size += SFrameChunkRecordHeaderBytes + len(record.Frame)
	}
	out := make([]byte, 0, size)
	out = append(out, SFrameChunkMagic...)
	for _, record := range records {
		out = AppendSFrameChunkRecord(out, record)
	}
	return out
}

func AppendSFrameChunkRecord(chunk []byte, record SFrameChunkRecord) []byte {
	chunk = binary.BigEndian.AppendUint32(chunk, uint32(len(record.Frame)))
	chunk = binary.BigEndian.AppendUint64(chunk, record.AtUS)
	chunk = binary.BigEndian.AppendUint32(chunk, record.RTPTimestamp)
	chunk = append(chunk, record.Layer, record.Flags)
	return append(chunk, record.Frame...)
}

func ParseSFrameChunk(data []byte) ([]SFrameChunkRecord, error) {
	if len(data) < len(SFrameChunkMagic) || !bytes.Equal(data[:len(SFrameChunkMagic)], SFrameChunkMagic) {
		return nil, ErrSFrameChunk
	}
	records := []SFrameChunkRecord{}
	offset := len(SFrameChunkMagic)
	last := uint64(0)
	for offset < len(data) {
		if len(data)-offset < SFrameChunkRecordHeaderBytes {
			return nil, ErrSFrameChunk
		}
		length := binary.BigEndian.Uint32(data[offset:])
		atUS := binary.BigEndian.Uint64(data[offset+4:])
		layer, flags := data[offset+16], data[offset+17]
		if length == 0 || length > SFrameChunkMaxFrameBytes || layer > 2 || flags&^sframeChunkFlagsKnown != 0 || atUS < last {
			return nil, ErrSFrameChunk
		}
		start := offset + SFrameChunkRecordHeaderBytes
		if uint64(len(data)-start) < uint64(length) {
			return nil, ErrSFrameChunk
		}
		records = append(records, SFrameChunkRecord{AtUS: atUS, RTPTimestamp: binary.BigEndian.Uint32(data[offset+12:]), Layer: layer,
			Flags: flags, Frame: data[start : start+int(length)]})
		last = atUS
		offset = start + int(length)
	}
	return records, nil
}

var (
	RecordChunkURIPattern    = regexp.MustCompile(`^tracks/t_[A-Za-z0-9_-]{1,40}/c(0|[1-9][0-9]{0,8})\.sfr$`)
	RecordTimelineURIPattern = regexp.MustCompile(`^timeline/t(0|[1-9][0-9]{0,8})\.json$`)
	RecordIndexURIPattern    = regexp.MustCompile(`^index-(0|[1-9][0-9]{0,8})\.json$`)
)

func RecordChunkURI(trackID string, chunk int64) string {
	return "tracks/" + trackID + "/c" + strconv.FormatInt(chunk, 10) + ".sfr"
}

func RecordTimelineURI(page int64) string {
	return "timeline/t" + strconv.FormatInt(page, 10) + ".json"
}

func RecordIndexURI(page int64) string { return "index-" + strconv.FormatInt(page, 10) + ".json" }

const RecordTimelineSchema = "beam-media-record-timeline/v1"

const (
	RecordTimelinePageMaxEvents = 1024
	RecordStateMaxParticipants  = 1000
	RecordStateMaxTracks        = 2000
)

const (
	RecordEventState             = "state"
	RecordEventParticipantJoined = "participant_joined"
	RecordEventParticipantLeft   = "participant_left"
	RecordEventTrackPublished    = "track_published"
	RecordEventTrackUnpublished  = "track_unpublished"
	RecordEventTrackMuted        = "track_muted"
	RecordEventTrackUnmuted      = "track_unmuted"
	RecordEventActiveSpeakers    = "active_speakers"
)

var recordEventFields = map[string][]string{
	RecordEventState:             {"participants", "tracks"},
	RecordEventParticipantJoined: {"participant"},
	RecordEventParticipantLeft:   {"participant_id"},
	RecordEventTrackPublished:    {"track"},
	RecordEventTrackUnpublished:  {"track_id", "participant_id"},
	RecordEventTrackMuted:        {"track_id", "participant_id"},
	RecordEventTrackUnmuted:      {"track_id", "participant_id"},
	RecordEventActiveSpeakers:    {"speakers", "dominant_id"},
}

type RecordParticipant struct {
	ParticipantID string `json:"participant_id"`
	Identity      string `json:"identity"`
	Kind          string `json:"kind"`
	Role          string `json:"role"`
}

type RecordTrack struct {
	TrackID       string `json:"track_id"`
	ParticipantID string `json:"participant_id"`
	Kind          string `json:"kind"`
	Source        string `json:"source"`
	Codec         string `json:"codec"`
	Muted         bool   `json:"muted"`
}

type RecordSpeaker struct {
	ParticipantID string `json:"participant_id"`
	TrackID       string `json:"track_id"`
}

type RecordTimelineEvent struct {
	Type          string
	AtMS          int64
	Participants  []RecordParticipant
	Tracks        []RecordTrack
	Participant   *RecordParticipant
	ParticipantID string
	Track         *RecordTrack
	TrackID       string
	Speakers      []RecordSpeaker
	DominantID    *string
}

func (event RecordTimelineEvent) MarshalJSON() ([]byte, error) {
	fields, known := recordEventFields[event.Type]
	if !known {
		return nil, errors.New("mediacontracts: unknown timeline event type " + event.Type)
	}
	out := map[string]any{"type": event.Type, "at_ms": event.AtMS}
	for _, field := range fields {
		switch field {
		case "participants":
			out[field] = nonNil(event.Participants)
		case "tracks":
			out[field] = nonNil(event.Tracks)
		case "participant":
			out[field] = event.Participant
		case "participant_id":
			out[field] = event.ParticipantID
		case "track":
			out[field] = event.Track
		case "track_id":
			out[field] = event.TrackID
		case "speakers":
			out[field] = nonNil(event.Speakers)
		case "dominant_id":
			out[field] = event.DominantID
		}
	}
	return marshalCanonical(out)
}

func (event *RecordTimelineEvent) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type          string              `json:"type"`
		AtMS          int64               `json:"at_ms"`
		Participants  []RecordParticipant `json:"participants"`
		Tracks        []RecordTrack       `json:"tracks"`
		Participant   *RecordParticipant  `json:"participant"`
		ParticipantID string              `json:"participant_id"`
		Track         *RecordTrack        `json:"track"`
		TrackID       string              `json:"track_id"`
		Speakers      []RecordSpeaker     `json:"speakers"`
		DominantID    *string             `json:"dominant_id"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*event = RecordTimelineEvent{Type: raw.Type, AtMS: raw.AtMS, Participants: raw.Participants, Tracks: raw.Tracks, Participant: raw.Participant,
		ParticipantID: raw.ParticipantID, Track: raw.Track, TrackID: raw.TrackID, Speakers: raw.Speakers, DominantID: raw.DominantID}
	return nil
}

func nonNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

type RecordTimelinePage struct {
	SchemaVersion string                `json:"schema_version"`
	RecordingID   string                `json:"recording_id"`
	Generation    int64                 `json:"generation"`
	Page          int64                 `json:"page"`
	Events        []RecordTimelineEvent `json:"events"`
}

type RecordIssue struct {
	Path    string
	Message string
}

func (issue *RecordIssue) Error() string {
	return "beam-media-record: " + issue.Path + ": " + issue.Message
}

func recordIssue(v *tv) error {
	return &RecordIssue{Path: v.issue.Path, Message: v.issue.Message}
}

var (
	recordParticipantIDPattern = regexp.MustCompile(`^p_[A-Za-z0-9_-]{1,40}$`)
	recordTrackIDPattern       = regexp.MustCompile(`^t_[A-Za-z0-9_-]{1,40}$`)
	recordIdentityPattern      = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)
	recordSessionIDPattern     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

var recordCodecs = []string{"opus", "vp8", "vp9", "h264", "h265", "av1"}

func (v *tv) recordParticipant(path string, value any) bool {
	participant, ok := v.object(path, value, "participant_id", "identity", "kind", "role")
	if !ok {
		return false
	}
	if _, ok := v.str(join(path, "participant_id"), participant["participant_id"], recordParticipantIDPattern); !ok {
		return false
	}
	if _, ok := v.str(join(path, "identity"), participant["identity"], recordIdentityPattern); !ok {
		return false
	}
	if _, ok := v.enum(join(path, "kind"), participant["kind"], ParticipantKinds...); !ok {
		return false
	}
	_, ok = v.enum(join(path, "role"), participant["role"], RoleSubscribe, RolePublish, RoleAdmin)
	return ok
}

func (v *tv) recordTrack(path string, value any) bool {
	track, ok := v.object(path, value, "track_id", "participant_id", "kind", "source", "codec", "muted")
	if !ok {
		return false
	}
	if _, ok := v.str(join(path, "track_id"), track["track_id"], recordTrackIDPattern); !ok {
		return false
	}
	if _, ok := v.str(join(path, "participant_id"), track["participant_id"], recordParticipantIDPattern); !ok {
		return false
	}
	if _, ok := v.enum(join(path, "kind"), track["kind"], "audio", "video"); !ok {
		return false
	}
	if _, ok := v.enum(join(path, "source"), track["source"], TrackSources...); !ok {
		return false
	}
	if _, ok := v.enum(join(path, "codec"), track["codec"], recordCodecs...); !ok {
		return false
	}
	if _, isBool := track["muted"].(bool); !isBool {
		return v.fail(join(path, "muted"), "expected boolean")
	}
	return true
}

func (v *tv) recordEvent(path string, value any) (string, int64, bool) {
	object, isObject := value.(map[string]any)
	if !isObject {
		return "", 0, v.fail(path, "expected object")
	}
	kind, isString := object["type"].(string)
	fields, known := recordEventFields[kind]
	if !isString || !known {
		return "", 0, v.fail(join(path, "type"), "invalid discriminator value")
	}
	event, ok := v.object(path, value, append([]string{"type", "at_ms"}, fields...)...)
	if !ok {
		return "", 0, false
	}
	atMS, ok := v.integer(join(path, "at_ms"), event["at_ms"], 0, maxSafe)
	if !ok {
		return "", 0, false
	}
	switch kind {
	case RecordEventState:
		participants, ok := v.array(join(path, "participants"), event["participants"], 0, RecordStateMaxParticipants)
		if !ok {
			return "", 0, false
		}
		for index, participant := range participants {
			if !v.recordParticipant(join(join(path, "participants"), index), participant) {
				return "", 0, false
			}
		}
		tracks, ok := v.array(join(path, "tracks"), event["tracks"], 0, RecordStateMaxTracks)
		if !ok {
			return "", 0, false
		}
		for index, track := range tracks {
			if !v.recordTrack(join(join(path, "tracks"), index), track) {
				return "", 0, false
			}
		}
	case RecordEventParticipantJoined:
		if !v.recordParticipant(join(path, "participant"), event["participant"]) {
			return "", 0, false
		}
	case RecordEventParticipantLeft:
		if _, ok := v.str(join(path, "participant_id"), event["participant_id"], recordParticipantIDPattern); !ok {
			return "", 0, false
		}
	case RecordEventTrackPublished:
		if !v.recordTrack(join(path, "track"), event["track"]) {
			return "", 0, false
		}
	case RecordEventTrackUnpublished, RecordEventTrackMuted, RecordEventTrackUnmuted:
		if _, ok := v.str(join(path, "track_id"), event["track_id"], recordTrackIDPattern); !ok {
			return "", 0, false
		}
		if _, ok := v.str(join(path, "participant_id"), event["participant_id"], recordParticipantIDPattern); !ok {
			return "", 0, false
		}
	case RecordEventActiveSpeakers:
		speakers, ok := v.array(join(path, "speakers"), event["speakers"], 0, 16)
		if !ok {
			return "", 0, false
		}
		for index, raw := range speakers {
			at := join(join(path, "speakers"), index)
			speaker, ok := v.object(at, raw, "participant_id", "track_id")
			if !ok {
				return "", 0, false
			}
			if _, ok := v.str(join(at, "participant_id"), speaker["participant_id"], recordParticipantIDPattern); !ok {
				return "", 0, false
			}
			if _, ok := v.str(join(at, "track_id"), speaker["track_id"], recordTrackIDPattern); !ok {
				return "", 0, false
			}
		}
		if _, ok := v.nullableStr(join(path, "dominant_id"), event["dominant_id"], recordParticipantIDPattern); !ok {
			return "", 0, false
		}
	}
	return kind, atMS, true
}

func ValidateRecordTimelinePageJSON(data []byte) (*RecordTimelinePage, error) {
	object, err := decodeObject(data)
	if err != nil {
		return nil, &RecordIssue{Path: "", Message: "not a JSON object"}
	}
	v := &tv{}
	if !v.recordTimelinePage(object) {
		return nil, recordIssue(v)
	}
	var page RecordTimelinePage
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (v *tv) recordTimelinePage(value any) bool {
	page, ok := v.object("", value, "schema_version", "recording_id", "generation", "page", "events")
	if !ok {
		return false
	}
	if _, ok := v.enum("schema_version", page["schema_version"], RecordTimelineSchema); !ok {
		return false
	}
	if _, ok := v.str("recording_id", page["recording_id"], recordingIDPattern); !ok {
		return false
	}
	if _, ok := v.integer("generation", page["generation"], 1, RecordingMaxGenerations); !ok {
		return false
	}
	number, ok := v.integer("page", page["page"], 0, maxSafe)
	if !ok {
		return false
	}
	events, ok := v.array("events", page["events"], 1, RecordTimelinePageMaxEvents)
	if !ok {
		return false
	}
	types := make([]string, len(events))
	times := make([]int64, len(events))
	for index, event := range events {
		if types[index], times[index], ok = v.recordEvent(join("events", index), event); !ok {
			return false
		}
	}
	for index := range events {
		first := number == 0 && index == 0
		if first != (types[index] == RecordEventState) {
			return v.fail(join(join("events", index), "type"), "a generation's first page opens with its only state event")
		}
		if index > 0 && times[index] < times[index-1] {
			return v.fail(join(join("events", index), "at_ms"), "events are in order of at_ms")
		}
	}
	return true
}

const RecordIndexPageMaxEntries = 2048

type RecordIndexEntry struct {
	URI    string `json:"uri"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type RecordIndexPage struct {
	SchemaVersion string             `json:"schema_version"`
	RecordingID   string             `json:"recording_id"`
	SessionID     string             `json:"session_id"`
	NodeID        string             `json:"node_id"`
	Generation    int64              `json:"generation"`
	Page          int64              `json:"page"`
	Ended         bool               `json:"ended"`
	Entries       []RecordIndexEntry `json:"entries"`
}

func ValidateRecordIndexPageJSON(data []byte) (*RecordIndexPage, error) {
	object, err := decodeObject(data)
	if err != nil {
		return nil, &RecordIssue{Path: "", Message: "not a JSON object"}
	}
	v := &tv{}
	if !v.recordIndexPage(object) {
		return nil, recordIssue(v)
	}
	var page RecordIndexPage
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (v *tv) recordIndexPage(value any) bool {
	page, ok := v.object("", value, "schema_version", "recording_id", "session_id", "node_id", "generation", "page", "ended", "entries")
	if !ok {
		return false
	}
	if _, ok := v.enum("schema_version", page["schema_version"], RecordIndexSchema); !ok {
		return false
	}
	if _, ok := v.str("recording_id", page["recording_id"], recordingIDPattern); !ok {
		return false
	}
	if _, ok := v.str("session_id", page["session_id"], recordSessionIDPattern); !ok {
		return false
	}
	if _, ok := v.str("node_id", page["node_id"], nodeIDPattern); !ok {
		return false
	}
	if _, ok := v.integer("generation", page["generation"], 1, RecordingMaxGenerations); !ok {
		return false
	}
	if _, ok := v.integer("page", page["page"], 0, maxSafe); !ok {
		return false
	}
	if _, isBool := page["ended"].(bool); !isBool {
		return v.fail("ended", "expected boolean")
	}
	entries, ok := v.array("entries", page["entries"], 0, RecordIndexPageMaxEntries)
	if !ok {
		return false
	}
	uris := make([]string, len(entries))
	for index, raw := range entries {
		path := join("entries", index)
		entry, ok := v.object(path, raw, "uri", "sha256", "bytes")
		if !ok {
			return false
		}
		uri, isString := entry["uri"].(string)
		if !isString {
			return v.fail(join(path, "uri"), "expected string")
		}
		if !RecordChunkURIPattern.MatchString(uri) && !RecordTimelineURIPattern.MatchString(uri) {
			return v.fail(join(path, "uri"), "a chunk or timeline page")
		}
		if _, ok := v.str(join(path, "sha256"), entry["sha256"], sha256HexPattern); !ok {
			return false
		}
		if _, ok := v.integer(join(path, "bytes"), entry["bytes"], 1, maxSafe); !ok {
			return false
		}
		uris[index] = uri
	}
	seen := map[string]bool{}
	for index, uri := range uris {
		if seen[uri] {
			return v.fail(join(join("entries", index), "uri"), "duplicate uri")
		}
		seen[uri] = true
	}
	return true
}

var (
	ErrRecordIndexEnvelope = errors.New("mediacontracts: the index page's envelope does not verify or is not beam-media-record-index/v1")
	ErrRecordIndexMismatch = errors.New("mediacontracts: the index page belongs to another recording, session, node or generation")
)

type RecordIndexExpectation struct {
	RecordingID string
	SessionID   string
	NodeID      string
	PublicKey   []byte
	Generation  int64
}

func OpenRecordIndexPage(envelope SignedEnvelope, expected RecordIndexExpectation) (*RecordIndexPage, error) {
	payload, err := OpenEnvelope(envelope, RecordIndexSchema, expected.PublicKey)
	if err != nil {
		return nil, ErrRecordIndexEnvelope
	}
	page, err := ValidateRecordIndexPageJSON(payload)
	if err != nil {
		return nil, ErrRecordIndexEnvelope
	}
	if page.RecordingID != expected.RecordingID || page.SessionID != expected.SessionID || page.NodeID != expected.NodeID ||
		page.Generation != expected.Generation {
		return nil, ErrRecordIndexMismatch
	}
	return page, nil
}

func CheckRecordObject(page RecordIndexPage, uri string, body []byte) bool {
	for _, entry := range page.Entries {
		if entry.URI == uri {
			digest := sha256.Sum256(body)
			return entry.Bytes == int64(len(body)) && hex.EncodeToString(digest[:]) == entry.SHA256
		}
	}
	return false
}

const SFrameRecordingFileSchema = "beam-media-sframe-recording/v1"

const SFrameRecordingMaxTracks = 2000

type SFrameRecordingTrack struct {
	TrackID string `json:"track_id"`
	Chunks  int64  `json:"chunks"`
}

type SFrameRecordingFile struct {
	SchemaVersion string                 `json:"schema_version"`
	RecordingID   string                 `json:"recording_id"`
	SessionID     string                 `json:"session_id"`
	Generation    int64                  `json:"generation"`
	RecordNodeID  string                 `json:"record_node_id"`
	RecordNodeKey string                 `json:"record_node_key"`
	Complete      bool                   `json:"complete"`
	StartedAtMS   int64                  `json:"started_at_ms"`
	DurationMS    int64                  `json:"duration_ms"`
	Bytes         int64                  `json:"bytes"`
	Tracks        []SFrameRecordingTrack `json:"tracks"`
	TimelinePages int64                  `json:"timeline_pages"`
	IndexPages    int64                  `json:"index_pages"`
	UpdatedAtMS   int64                  `json:"updated_at_ms"`
}

func ValidateSFrameRecordingFileJSON(data []byte) (*SFrameRecordingFile, error) {
	object, err := decodeObject(data)
	if err != nil {
		return nil, &RecordIssue{Path: "", Message: "not a JSON object"}
	}
	v := &tv{}
	if !v.sframeRecordingFile(object) {
		return nil, recordIssue(v)
	}
	var file SFrameRecordingFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	return &file, nil
}

func (v *tv) sframeRecordingFile(value any) bool {
	file, ok := v.object("", value, "schema_version", "recording_id", "session_id", "generation", "record_node_id", "record_node_key",
		"complete", "started_at_ms", "duration_ms", "bytes", "tracks", "timeline_pages", "index_pages", "updated_at_ms")
	if !ok {
		return false
	}
	if _, ok := v.enum("schema_version", file["schema_version"], SFrameRecordingFileSchema); !ok {
		return false
	}
	if _, ok := v.str("recording_id", file["recording_id"], recordingIDPattern); !ok {
		return false
	}
	if _, ok := v.str("session_id", file["session_id"], recordSessionIDPattern); !ok {
		return false
	}
	if _, ok := v.integer("generation", file["generation"], 1, RecordingMaxGenerations); !ok {
		return false
	}
	if _, ok := v.str("record_node_id", file["record_node_id"], nodeIDPattern); !ok {
		return false
	}
	key, ok := v.str("record_node_key", file["record_node_key"], publicKeyPattern)
	if !ok {
		return false
	}
	if decoded, err := DecodeB64URL(key); err != nil || len(decoded) != 32 {
		return v.fail("record_node_key", "invalid format")
	}
	if _, isBool := file["complete"].(bool); !isBool {
		return v.fail("complete", "expected boolean")
	}
	for _, field := range []string{"started_at_ms", "duration_ms", "bytes"} {
		if _, ok := v.integer(field, file[field], 0, maxSafe); !ok {
			return false
		}
	}
	tracks, ok := v.array("tracks", file["tracks"], 0, SFrameRecordingMaxTracks)
	if !ok {
		return false
	}
	ids := make([]string, len(tracks))
	for index, raw := range tracks {
		path := join("tracks", index)
		track, ok := v.object(path, raw, "track_id", "chunks")
		if !ok {
			return false
		}
		if ids[index], ok = v.str(join(path, "track_id"), track["track_id"], recordTrackIDPattern); !ok {
			return false
		}
		if _, ok := v.integer(join(path, "chunks"), track["chunks"], 1, maxSafe); !ok {
			return false
		}
	}
	for _, field := range []string{"timeline_pages", "index_pages"} {
		if _, ok := v.integer(field, file[field], 1, maxSafe); !ok {
			return false
		}
	}
	if _, ok := v.integer("updated_at_ms", file["updated_at_ms"], 0, maxSafe); !ok {
		return false
	}
	seen := map[string]bool{}
	for index, id := range ids {
		if seen[id] {
			return v.fail(join(join("tracks", index), "track_id"), "duplicate track_id")
		}
		seen[id] = true
	}
	return true
}

var ErrRecordingResource = errors.New("mediacontracts: invalid recording format or recording key")

func ValidateRecording(recording Recording) error {
	if recording.Format != "hls" && recording.Format != "sframe" ||
		recording.PublicKey != nil && !valid32(*recording.PublicKey) ||
		recording.RecordingKeyID != nil && !RecordingKeyIDPattern.MatchString(*recording.RecordingKeyID) {
		return ErrRecordingResource
	}
	return nil
}
