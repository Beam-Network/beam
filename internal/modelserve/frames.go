package modelserve

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

const (
	FrameLoad       = "load"
	FrameCall       = "call"
	FrameJob        = "job"
	FrameMediaOpen  = "media.open"
	FrameMediaFrame = "media.frame"
	FrameMediaClose = "media.close"
	FrameCancel     = "cancel"
	FrameShutdown   = "shutdown"
)

const (
	FrameReady       = "ready"
	FrameLog         = "log"
	FrameFailed      = "failed"
	FrameChunk       = "chunk"
	FrameResult      = "result"
	FrameProgress    = "progress"
	FrameError       = "error"
	FrameMediaOpened = "media.opened"
	FrameMediaOut    = "media.out"
	FrameMediaStats  = "media.stats"
	FrameMediaClosed = "media.closed"
)

const FrameMediaKeyframe = "media.keyframe"

const (
	MediaCloseDetached       = "detached"
	MediaCloseSourceEnded    = "source_ended"
	MediaCloseLeaseLost      = "lease_lost"
	MediaCloseSessionStopped = "session_stopped"
	MediaCloseError          = "error"
)

var MediaCloseReasons = []string{MediaCloseDetached, MediaCloseSourceEnded, MediaCloseLeaseLost, MediaCloseSessionStopped, MediaCloseError}

const (
	MaxMediaOutputCodecs = 4

	MaxMediaFmtpChars = 512
)

type LoadModel struct {
	Format string `json:"format"`

	Path string `json:"path"`

	Entry string      `json:"entry,omitempty"`
	Files []ModelFile `json:"files,omitempty"`
	Base  *LoadModel  `json:"base,omitempty"`

	Source   string `json:"source,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Revision string `json:"revision,omitempty"`
}

func baseLoadModel(base ModelSource, path string) *LoadModel {
	return &LoadModel{Format: base.Format, Path: path, Entry: base.EntryPath(), Files: base.Files,
		Source: base.Source, Endpoint: base.Endpoint, Repo: base.Repo, Revision: base.Revision}
}

type LoadFrame struct {
	Type     string                     `json:"type"`
	Protocol string                     `json:"protocol"`
	Model    LoadModel                  `json:"model"`
	Options  map[string]json.RawMessage `json:"options,omitempty"`

	Concurrency *int `json:"concurrency,omitempty"`
}

type CallFrame struct {
	Type      string                     `json:"type"`
	RequestID string                     `json:"requestId"`
	Operation string                     `json:"operation"`
	Input     map[string]json.RawMessage `json:"input"`
}

type JobFrame struct {
	Type       string                     `json:"type"`
	JobID      string                     `json:"jobId"`
	Operation  string                     `json:"operation"`
	Inputs     map[string]string          `json:"inputs"`
	Parameters map[string]json.RawMessage `json:"parameters,omitempty"`
	OutDir     string                     `json:"outDir"`
}

type MediaInput struct {
	Kind  string `json:"kind"`
	Codec string `json:"codec"`
	Fmtp  string `json:"fmtp,omitempty"`
}

type MediaOutputOffer struct {
	Codecs []string `json:"codecs"`
}

type MediaFramesDir struct {
	Dir string `json:"dir"`
}

type MediaOpenFrame struct {
	Type         string           `json:"type"`
	AttachmentID string           `json:"attachmentId"`
	Operation    string           `json:"operation"`
	Input        MediaInput       `json:"input"`
	Output       MediaOutputOffer `json:"output"`
	MaxFPS       int              `json:"maxFps"`
	MaxWidth     int              `json:"maxWidth"`
	MaxHeight    *int             `json:"maxHeight,omitempty"`

	Parameters map[string]json.RawMessage `json:"parameters,omitempty"`
	Frames     MediaFramesDir             `json:"frames"`
}

type MediaFrameFrame struct {
	Type         string `json:"type"`
	AttachmentID string `json:"attachmentId"`
	Seq          int64  `json:"seq"`
	TS           int64  `json:"ts"`
	Key          bool   `json:"key"`
	Data         string `json:"data,omitempty"`
	Path         string `json:"path,omitempty"`
}

type MediaKeyframeFrame struct {
	Type         string `json:"type"`
	AttachmentID string `json:"attachmentId"`
}

type MediaCloseFrame struct {
	Type         string `json:"type"`
	AttachmentID string `json:"attachmentId"`
	Reason       string `json:"reason"`
}

type CancelFrame struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId,omitempty"`
	JobID     string `json:"jobId,omitempty"`
}

type ShutdownFrame struct {
	Type string `json:"type"`
}

type ReadyFrame struct {
	Type       string   `json:"type"`
	Operations []string `json:"operations"`
}

type LogFrame struct {
	Type    string `json:"type"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

type FailedFrame struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ChunkFrame struct {
	Type      string `json:"type"`
	RequestID string `json:"requestId"`
	Field     string `json:"field,omitempty"`
	Delta     string `json:"delta"`

	fieldSet bool
}

type CallResultFrame struct {
	Type      string                     `json:"type"`
	RequestID string                     `json:"requestId"`
	Output    map[string]json.RawMessage `json:"output"`
	Usage     map[string]json.RawMessage `json:"usage,omitempty"`
}

type JobResultFrame struct {
	Type    string            `json:"type"`
	JobID   string            `json:"jobId"`
	Outputs map[string]string `json:"outputs"`
}

type ProgressFrame struct {
	Type     string   `json:"type"`
	JobID    string   `json:"jobId"`
	Fraction *float64 `json:"fraction,omitempty"`
	Done     *int64   `json:"done,omitempty"`
	Total    *int64   `json:"total,omitempty"`
	Message  string   `json:"message,omitempty"`

	Preview *JobPreview `json:"preview,omitempty"`
}

type ErrorFrame struct {
	Type         string `json:"type"`
	RequestID    string `json:"requestId,omitempty"`
	JobID        string `json:"jobId,omitempty"`
	AttachmentID string `json:"attachmentId,omitempty"`
	Code         string `json:"code"`
	Message      string `json:"message"`
}

type MediaCodecChoice struct {
	Codec string `json:"codec"`
}

type MediaOpenedFrame struct {
	Type         string           `json:"type"`
	AttachmentID string           `json:"attachmentId"`
	Output       MediaCodecChoice `json:"output"`
}

type MediaOutFrame struct {
	Type         string `json:"type"`
	AttachmentID string `json:"attachmentId"`
	Seq          int64  `json:"seq"`
	TS           int64  `json:"ts"`
	Key          bool   `json:"key"`
	Data         string `json:"data,omitempty"`
	Path         string `json:"path,omitempty"`
}

type MediaStatsFrame struct {
	Type         string `json:"type"`
	AttachmentID string `json:"attachmentId"`
	Decoded      int64  `json:"decoded"`
	Processed    int64  `json:"processed"`
	Dropped      int64  `json:"dropped"`
}

type MediaClosedFrame struct {
	Type         string `json:"type"`
	AttachmentID string `json:"attachmentId"`
	Decoded      int64  `json:"decoded"`
	Processed    int64  `json:"processed"`
	Dropped      int64  `json:"dropped"`
}

func ParseProgramFrame(data []byte) (any, error) {
	if compactJSONBytes(data)+1 > MaxProgramLineBytes {
		return nil, invalidf("a line exceeds %d bytes", MaxProgramLineBytes)
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, invalidf("a frame is a JSON object with a type: %v", err)
	}
	keys := objectKeys(data)
	var frame interface{ validate() error }
	switch head.Type {
	case FrameLoad:
		frame = &LoadFrame{}
	case FrameCall:
		frame = &CallFrame{}
	case FrameJob:
		frame = &JobFrame{}
	case FrameMediaOpen:
		frame = &MediaOpenFrame{}
	case FrameMediaFrame:
		frame = &MediaFrameFrame{}
	case FrameMediaClose:
		frame = &MediaCloseFrame{}
	case FrameMediaKeyframe:
		frame = &MediaKeyframeFrame{}
	case FrameCancel:
		frame = &CancelFrame{}
	case FrameShutdown:
		frame = &ShutdownFrame{}
	case FrameReady:
		frame = &ReadyFrame{}
	case FrameLog:
		frame = &LogFrame{}
	case FrameFailed:
		frame = &FailedFrame{}
	case FrameChunk:
		frame = &ChunkFrame{}

		if keys["field"] {
			var object map[string]json.RawMessage
			if json.Unmarshal(data, &object) == nil {
				if raw := strings.TrimSpace(string(object["field"])); raw == "null" || raw == `""` {
					delete(object, "field")
					data, _ = json.Marshal(object)
				}
			}
		}
	case FrameResult:
		if keys["jobId"] {
			frame = &JobResultFrame{}
		} else {
			frame = &CallResultFrame{}
		}
	case FrameProgress:
		frame = &ProgressFrame{}
	case FrameError:
		frame = &ErrorFrame{}
	case FrameMediaOpened:
		frame = &MediaOpenedFrame{}
	case FrameMediaOut:
		frame = &MediaOutFrame{}
	case FrameMediaStats:
		frame = &MediaStatsFrame{}
	case FrameMediaClosed:
		frame = &MediaClosedFrame{}
	default:
		return nil, invalidf("frame type %q is not part of %s", head.Type, ProgramProtocol)
	}
	if err := decodeStrict(data, frame); err != nil {
		return nil, invalidf("%s frame: %v", head.Type, err)
	}
	if chunk, ok := frame.(*ChunkFrame); ok {
		chunk.fieldSet = keys["field"]
	}
	if err := frame.validate(); err != nil {
		return nil, invalidf("%s frame: %v", head.Type, err)
	}
	return frame, nil
}

func checkID(pattern interface{ MatchString(string) bool }, value, name string) error {
	if !pattern.MatchString(value) {
		return fmt.Errorf("%s %q is invalid", name, value)
	}
	return nil
}

func (frame *LoadFrame) validate() error {
	if frame.Protocol != ProgramProtocol {
		return fmt.Errorf("protocol is %s", ProgramProtocol)
	}
	if err := frame.Model.validate(); err != nil {
		return err
	}
	if frame.Concurrency != nil && (*frame.Concurrency < 1 || *frame.Concurrency > MaxConcurrency) {
		return fmt.Errorf("concurrency is within 1 and %d", MaxConcurrency)
	}
	if frame.Model.Source != "" || frame.Model.Endpoint != "" || frame.Model.Repo != "" || frame.Model.Revision != "" {
		return fmt.Errorf("only a base model names its repository")
	}
	if base := frame.Model.Base; base != nil {
		if base.Base != nil {
			return fmt.Errorf("a base model has no base")
		}
		switch {
		case base.Source != "huggingface" && base.Source != "beam-hub":
			return fmt.Errorf("a base model's source is huggingface or beam-hub")
		case !repoPattern.MatchString(base.Repo) || !revisionPattern.MatchString(base.Revision):
			return fmt.Errorf("a base model names its repo and its 40-hex revision")
		case (base.Source == "beam-hub") != (base.Endpoint != ""):
			return fmt.Errorf("a beam-hub base names its Hub's endpoint, a huggingface base none")
		case base.Endpoint != "" && !validHubOrigin(base.Endpoint):
			return fmt.Errorf("a beam-hub base's endpoint is an https origin as serialized")
		}
		return base.validate()
	}
	return nil
}

func (model LoadModel) validate() error {
	if !formatIDPattern.MatchString(model.Format) || !framePath(model.Path) {
		return fmt.Errorf("model format or path is invalid")
	}
	if model.Entry != "" && !safeRelativePath(model.Entry) {
		return fmt.Errorf("model entry is not a safe relative path")
	}
	if len(model.Files) > MaxModelFiles {
		return fmt.Errorf("a model lists at most %d files", MaxModelFiles)
	}
	for _, file := range model.Files {
		if !safeRelativePath(file.Path) || file.Size < 0 || (file.SHA256 != "" && !sha256Pattern.MatchString(file.SHA256)) {
			return fmt.Errorf("model file %q is invalid", file.Path)
		}
	}
	return nil
}

func (frame *CallFrame) validate() error {
	if err := checkID(requestIDPattern, frame.RequestID, "requestId"); err != nil {
		return err
	}
	if err := checkID(operationNamePattern, frame.Operation, "operation"); err != nil {
		return err
	}
	if frame.Input == nil {
		return fmt.Errorf("input is required")
	}
	return nil
}

func (frame *JobFrame) validate() error {
	if err := checkID(jobIDPattern, frame.JobID, "jobId"); err != nil {
		return err
	}
	if err := checkID(operationNamePattern, frame.Operation, "operation"); err != nil {
		return err
	}
	for _, field := range sortedNames(frame.Inputs) {
		if !fieldNamePattern.MatchString(field) || !framePath(frame.Inputs[field]) {
			return fmt.Errorf("input %q is invalid", field)
		}
	}
	if !framePath(frame.OutDir) {
		return fmt.Errorf("outDir is invalid")
	}
	return nil
}

func (frame *MediaOpenFrame) validate() error {
	if err := checkID(attachmentIDPattern, frame.AttachmentID, "attachmentId"); err != nil {
		return err
	}
	if err := checkID(operationNamePattern, frame.Operation, "operation"); err != nil {
		return err
	}
	if frame.Input.Kind != "video" || !contains(MediaCodecs, frame.Input.Codec) {
		return fmt.Errorf("input is a video track in %s", strings.Join(MediaCodecs, " or "))
	}
	if !mediaFmtp(frame.Input.Fmtp) {
		return fmt.Errorf("input.fmtp is at most %d printable characters", MaxMediaFmtpChars)
	}
	codecs := frame.Output.Codecs
	if len(codecs) < 1 || len(codecs) > MaxMediaOutputCodecs {
		return fmt.Errorf("output.codecs lists 1 to %d codecs", MaxMediaOutputCodecs)
	}
	for index, codec := range codecs {
		if !contains(MediaCodecs, codec) || slices.Index(codecs, codec) != index {
			return fmt.Errorf("output codec %q is not one of %s, or is listed twice", codec, strings.Join(MediaCodecs, ", "))
		}
	}
	if frame.MaxFPS < 1 || frame.MaxFPS > 120 || frame.MaxWidth < 16 || frame.MaxWidth > 7680 ||
		(frame.MaxHeight != nil && (*frame.MaxHeight < 16 || *frame.MaxHeight > 7680)) {
		return fmt.Errorf("maxFps is 1 to 120, maxWidth and maxHeight 16 to 7680")
	}
	if !framePath(frame.Frames.Dir) {
		return fmt.Errorf("frames.dir is invalid")
	}
	return nil
}

func checkEncodedFields(seq, ts int64, data, path string) error {
	if seq < 0 || seq > maxSafeInteger || ts < 0 || ts > math.MaxUint32 {
		return fmt.Errorf("seq is at least 0 and ts a 32-bit RTP timestamp")
	}
	switch {
	case data != "" && path == "":
		if len(data) < 4 || !paddedBase64Pattern.MatchString(data) {
			return fmt.Errorf("data is padded base64")
		}
	case path != "" && data == "":
		if !mediaFrameName(path) {
			return fmt.Errorf("path is a file name of the frames folder")
		}
	default:
		return fmt.Errorf("a frame carries its data or a path, not both")
	}
	return nil
}

const maxSafeInteger = 1<<53 - 1

func mediaFmtp(value string) bool {
	if len(value) > MaxMediaFmtpChars {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

func (frame *MediaFrameFrame) validate() error {
	if err := checkID(attachmentIDPattern, frame.AttachmentID, "attachmentId"); err != nil {
		return err
	}
	return checkEncodedFields(frame.Seq, frame.TS, frame.Data, frame.Path)
}

func (frame *MediaKeyframeFrame) validate() error {
	return checkID(attachmentIDPattern, frame.AttachmentID, "attachmentId")
}

func (frame *MediaCloseFrame) validate() error {
	if err := checkID(attachmentIDPattern, frame.AttachmentID, "attachmentId"); err != nil {
		return err
	}
	if !contains(MediaCloseReasons, frame.Reason) {
		return fmt.Errorf("reason is one of %s", strings.Join(MediaCloseReasons, ", "))
	}
	return nil
}

func (frame *CancelFrame) validate() error {
	switch {
	case frame.RequestID != "" && frame.JobID == "":
		return checkID(requestIDPattern, frame.RequestID, "requestId")
	case frame.JobID != "" && frame.RequestID == "":
		return checkID(jobIDPattern, frame.JobID, "jobId")
	}
	return fmt.Errorf("cancel names one requestId or one jobId")
}

func (frame *ShutdownFrame) validate() error { return nil }

func (frame *ReadyFrame) validate() error {
	if len(frame.Operations) < 1 || len(frame.Operations) > MaxOperations {
		return fmt.Errorf("ready lists 1 to %d operations", MaxOperations)
	}
	for index, name := range frame.Operations {
		if !operationNamePattern.MatchString(name) || slices.Index(frame.Operations, name) != index {
			return fmt.Errorf("operation %q is invalid or listed twice", name)
		}
	}
	return nil
}

func (frame *LogFrame) validate() error {
	if !contains([]string{"debug", "info", "warn", "error"}, frame.Level) || jsLength(frame.Message) > 2048 {
		return fmt.Errorf("level or message is invalid")
	}
	return nil
}

func (frame *FailedFrame) validate() error {
	if !programErrorCodePattern.MatchString(frame.Code) || jsLength(frame.Message) > 2000 {
		return fmt.Errorf("code or message is invalid")
	}
	return nil
}

func (frame *ChunkFrame) validate() error {
	if err := checkID(requestIDPattern, frame.RequestID, "requestId"); err != nil {
		return err
	}
	if frame.Field != "" && !fieldNamePattern.MatchString(frame.Field) {
		return fmt.Errorf("field %q is not a field name", frame.Field)
	}
	if len(frame.Delta) < 1 || len(frame.Delta) > MaxDeltaBytes {
		return fmt.Errorf("a delta is 1 to %d bytes", MaxDeltaBytes)
	}
	return nil
}

func (frame *CallResultFrame) validate() error {
	if err := checkID(requestIDPattern, frame.RequestID, "requestId"); err != nil {
		return err
	}
	if frame.Output == nil {
		return fmt.Errorf("output is required")
	}
	return nil
}

func (frame *JobResultFrame) validate() error {
	if err := checkID(jobIDPattern, frame.JobID, "jobId"); err != nil {
		return err
	}
	for _, field := range sortedNames(frame.Outputs) {
		if !fieldNamePattern.MatchString(field) || !safeRelativePath(frame.Outputs[field]) {
			return fmt.Errorf("output %q is not a safe path relative to outDir", field)
		}
	}
	return nil
}

func (frame *ProgressFrame) validate() error {
	if err := checkID(jobIDPattern, frame.JobID, "jobId"); err != nil {
		return err
	}
	return checkJobProgress(frame.Fraction, frame.Done, frame.Total, frame.Message, frame.Preview)
}

func (frame *ErrorFrame) validate() error {
	targets := 0
	for _, check := range []struct {
		value   string
		pattern interface{ MatchString(string) bool }
	}{{frame.RequestID, requestIDPattern}, {frame.JobID, jobIDPattern}, {frame.AttachmentID, attachmentIDPattern}} {
		if check.value == "" {
			continue
		}
		targets++
		if !check.pattern.MatchString(check.value) {
			return fmt.Errorf("id %q is invalid", check.value)
		}
	}
	if targets != 1 {
		return fmt.Errorf("an error names one call, job or media stream")
	}
	if !programErrorCodePattern.MatchString(frame.Code) || jsLength(frame.Message) > 2000 {
		return fmt.Errorf("code or message is invalid")
	}
	return nil
}

func (frame *MediaOpenedFrame) validate() error {
	if err := checkID(attachmentIDPattern, frame.AttachmentID, "attachmentId"); err != nil {
		return err
	}
	if !contains(MediaCodecs, frame.Output.Codec) {
		return fmt.Errorf("output.codec is one of %s", strings.Join(MediaCodecs, ", "))
	}
	return nil
}

func (frame *MediaOutFrame) validate() error {
	if err := checkID(attachmentIDPattern, frame.AttachmentID, "attachmentId"); err != nil {
		return err
	}
	return checkEncodedFields(frame.Seq, frame.TS, frame.Data, frame.Path)
}

func checkMediaCounters(attachmentID string, counters ...int64) error {
	if err := checkID(attachmentIDPattern, attachmentID, "attachmentId"); err != nil {
		return err
	}
	for _, counter := range counters {
		if counter < 0 || counter > maxSafeInteger {
			return fmt.Errorf("counters are at least 0")
		}
	}
	return nil
}

func (frame *MediaStatsFrame) validate() error {
	return checkMediaCounters(frame.AttachmentID, frame.Decoded, frame.Processed, frame.Dropped)
}

func (frame *MediaClosedFrame) validate() error {
	return checkMediaCounters(frame.AttachmentID, frame.Decoded, frame.Processed, frame.Dropped)
}
