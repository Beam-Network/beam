package modelserve

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	RecordsCapability = "model-serving.records/v2"

	EnvServeRecords = "BEAM_SERVE_RECORDS"

	MaxRecordBytes = 16 << 20

	MaxRecordsBytes = 512 << 20

	RecordRetention = 90 * 24 * time.Hour

	maxRecordPageTurns = 1000

	recordPruneEvery = time.Hour
)

var recordIDPattern = regexp.MustCompile(`^mcall_[a-z0-9]{8,40}$`)

type CallKeep struct {
	RecordID string `json:"recordId"`
}

type RecordTurn struct {
	RequestID  string                     `json:"requestId"`
	Operation  string                     `json:"operation"`
	At         string                     `json:"at"`
	DurationMS *int64                     `json:"durationMs,omitempty"`
	Input      map[string]json.RawMessage `json:"input,omitempty"`
	Output     map[string]json.RawMessage `json:"output,omitempty"`
	Error      *RecordTurnError           `json:"error,omitempty"`
	Omitted    []string                   `json:"omitted,omitempty"`
}

type RecordTurnError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (turn RecordTurn) Validate() error {
	if !requestIDPattern.MatchString(turn.RequestID) || !operationNamePattern.MatchString(turn.Operation) {
		return invalidf("requestId or operation is invalid")
	}
	if _, err := time.Parse(time.RFC3339Nano, turn.At); err != nil {
		return invalidf("at is not an RFC 3339 time")
	}
	if turn.DurationMS != nil && *turn.DurationMS < 0 {
		return invalidf("durationMs is negative")
	}
	if turn.Error != nil && (turn.Error.Code == "" || len(turn.Error.Code) > 64 || len(turn.Error.Message) > 2000) {
		return invalidf("error is invalid")
	}
	if len(turn.Omitted) > 2 {
		return invalidf("omitted lists input and output at most")
	}
	for _, part := range turn.Omitted {
		if part != "input" && part != "output" {
			return invalidf("omitted lists input and output only")
		}
	}
	return nil
}

type RecordReadRequest struct {
	RecordID string `json:"recordId"`
	After    *int   `json:"after,omitempty"`
}

func ParseRecordReadRequest(data []byte) (RecordReadRequest, error) {
	var request RecordReadRequest
	if err := parsePayload(data, &request); err != nil {
		return RecordReadRequest{}, err
	}
	return request, request.Validate()
}

func (request RecordReadRequest) Validate() error {
	if !recordIDPattern.MatchString(request.RecordID) {
		return invalidf("recordId is invalid")
	}
	if request.After != nil && *request.After < 0 {
		return invalidf("after is 0 or more")
	}
	return nil
}

type RecordDeleteRequest struct {
	RecordID string `json:"recordId"`
}

func ParseRecordDeleteRequest(data []byte) (RecordDeleteRequest, error) {
	var request RecordDeleteRequest
	if err := parsePayload(data, &request); err != nil {
		return RecordDeleteRequest{}, err
	}
	return request, request.Validate()
}

func (request RecordDeleteRequest) Validate() error {
	if !recordIDPattern.MatchString(request.RecordID) {
		return invalidf("recordId is invalid")
	}
	return nil
}

type RecordReadResult struct {
	RecordID string       `json:"recordId"`
	Turns    []RecordTurn `json:"turns"`
	Next     *int         `json:"next,omitempty"`
}

func (result RecordReadResult) Validate() error {
	if !recordIDPattern.MatchString(result.RecordID) || result.Turns == nil || len(result.Turns) > maxRecordPageTurns {
		return invalidf("recordId or turns is invalid")
	}
	if result.Next != nil && *result.Next < 1 {
		return invalidf("next is 1 or more")
	}
	for _, turn := range result.Turns {
		if err := turn.Validate(); err != nil {
			return err
		}
	}
	return nil
}

type RecordDeleteResult struct {
	RecordID string `json:"recordId"`
	Deleted  bool   `json:"deleted"`
}

func (result RecordDeleteResult) Validate() error {
	if !recordIDPattern.MatchString(result.RecordID) {
		return invalidf("recordId is invalid")
	}
	return nil
}

type recordStore struct {
	dir      string
	logf     func(string, ...any)
	now      func() time.Time
	mu       sync.Mutex
	prunedAt time.Time
}

func RecordsEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv(EnvServeRecords)), "disabled")
}

func (s *recordStore) path(recordID string) string {
	return filepath.Join(s.dir, recordID+".jsonl")
}

func (s *recordStore) append(recordID string, turn RecordTurn) error {
	line, err := json.Marshal(turn)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := s.path(recordID)
	if info, err := os.Stat(path); err == nil && info.Size()+int64(len(line)) > MaxRecordBytes {
		return fmt.Errorf("record %s is full (%d bytes)", recordID, MaxRecordBytes)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(line); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if s.now().Sub(s.prunedAt) >= recordPruneEvery {
		s.prunedAt = s.now()
		s.prune()
	}
	return nil
}

func (s *recordStore) read(recordID string, after int) (RecordReadResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := os.Open(s.path(recordID))
	if errors.Is(err, os.ErrNotExist) {
		return RecordReadResult{}, failf(CodeNotFound, false, "no record %s on this agent", recordID)
	}
	if err != nil {
		return RecordReadResult{}, err
	}
	defer file.Close()
	result := RecordReadResult{RecordID: recordID, Turns: []RecordTurn{}}
	budget := MaxControlFrameBytes - 4096
	size := len(`{"recordId":"","turns":[],"next":null}`) + len(recordID) + 16
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64<<10), MaxRecordBytes)
	index := 0
	for scanner.Scan() {
		if index < after {
			index++
			continue
		}
		var turn RecordTurn
		if err := json.Unmarshal(scanner.Bytes(), &turn); err != nil {

			s.logf("model service record %s: turn %d is not readable: %v", recordID, index, err)
			break
		}
		whole, _ := json.Marshal(turn)
		encoded := len(whole)
		if len(result.Turns) > 0 && (size+encoded+1 > budget || len(result.Turns) == maxRecordPageTurns) {
			next := index
			result.Next = &next
			return result, nil
		}

		if size+encoded+1 > budget {
			encoded = fitTurn(&turn, budget-size-1)
		}
		result.Turns = append(result.Turns, turn)
		size += encoded + 1
		index++
	}
	if err := scanner.Err(); err != nil {
		return RecordReadResult{}, err
	}
	return result, nil
}

func fitTurn(turn *RecordTurn, room int) int {
	size := func() int {
		encoded, _ := json.Marshal(turn)
		return len(encoded)
	}
	current := size()
	if current > room && turn.Input != nil {
		turn.Input = nil
		turn.Omitted = append(turn.Omitted, "input")
		current = size()
	}
	if current > room && turn.Output != nil {
		turn.Output = nil
		turn.Omitted = append(turn.Omitted, "output")
		current = size()
	}
	return current
}

func (s *recordStore) remove(recordID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.path(recordID))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s *recordStore) prune() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	type record struct {
		path     string
		size     int64
		modified time.Time
	}
	records := []record{}
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		if s.now().Sub(info.ModTime()) > RecordRetention {
			if os.Remove(path) == nil {
				continue
			}
		}
		records = append(records, record{path: path, size: info.Size(), modified: info.ModTime()})
		total += info.Size()
	}
	sort.Slice(records, func(i, j int) bool { return records[i].modified.Before(records[j].modified) })
	for _, entry := range records {
		if total <= MaxRecordsBytes {
			break
		}
		if os.Remove(entry.path) == nil {
			total -= entry.size
		}
	}
}

func (m *Manager) keepTurn(request CallRequest, result map[string]any, callErr error, started time.Time) {
	turn := RecordTurn{RequestID: request.RequestID, Operation: request.Operation, At: m.now().UTC().Format(time.RFC3339Nano), Input: request.Input}
	elapsed := m.now().Sub(started).Milliseconds()
	turn.DurationMS = &elapsed
	if callErr != nil {
		code, message := CodeProgramFailed, callErr.Error()
		var coded *Error
		if errors.As(callErr, &coded) {
			code, message = coded.Code, coded.Message
		}
		if len(message) > 2000 {
			message = message[:2000]
		}
		turn.Error = &RecordTurnError{Code: code, Message: message}
	} else {
		var reply CallResult
		if encoded, err := json.Marshal(result); err == nil && json.Unmarshal(encoded, &reply) == nil {
			turn.Output = reply.Output
			if reply.DurationMS > 0 {
				turn.DurationMS = &reply.DurationMS
			}
		}
	}
	if err := m.records.append(request.Keep.RecordID, turn); err != nil {
		m.logf("model service %s: the turn %s of record %s is not kept: %v", request.ServiceID, request.RequestID, request.Keep.RecordID, err)
	}
}

func resultMap(value any) (map[string]any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}
