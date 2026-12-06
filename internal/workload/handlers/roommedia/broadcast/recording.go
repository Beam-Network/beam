package broadcast

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var ErrRecordingStateLost = errors.New("recording_state_lost: the restarted recording writer lost its local recording index")

type RecordingIndex struct {
	mu      sync.Mutex
	file    *os.File
	lines   [][]byte
	resumed bool
}

func RecordingIndexPath(stateDir string, generation int64) string {
	return filepath.Join(stateDir, fmt.Sprintf("recording-index-g%d.jsonl", generation))
}

func OpenRecordingIndex(stateDir string, generation int64, mustExist bool) (*RecordingIndex, error) {
	path := RecordingIndexPath(stateDir, generation)
	index := &RecordingIndex{resumed: mustExist}
	if mustExist {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, ErrRecordingStateLost
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) > 0 && line[0] == '{' && json.Valid(line) {
				index.lines = append(index.lines, append([]byte(nil), line...))
			}
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("recording index: %w", err)
		}
		if len(data) > 0 && data[len(data)-1] != '\n' {
			if _, err := file.Write([]byte{'\n'}); err != nil {
				_ = file.Close()
				return nil, fmt.Errorf("recording index: %w", err)
			}
		}
		index.file = file
		return index, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("recording index: %w", err)
	}
	index.file = file
	return index, nil
}

func (i *RecordingIndex) Resumed() bool { return i != nil && i.resumed }

func (i *RecordingIndex) Lines() [][]byte {
	if i == nil {
		return nil
	}
	return i.lines
}

func (i *RecordingIndex) Append(entry any) error {
	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	_, err = i.file.Write(append(encoded, '\n'))
	return err
}

func (i *RecordingIndex) Sync() error {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.file.Sync()
}

func (i *RecordingIndex) Close() {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	_ = i.file.Close()
}

const ContentTypeOctets = "application/octet-stream"

func recordingContentType(key string) string {
	switch {
	case strings.HasSuffix(key, ".m3u8"):
		return ContentTypePlaylist
	case strings.HasSuffix(key, ".json"):
		return ContentTypeJSON
	case strings.HasSuffix(key, ".sfr"):
		return ContentTypeOctets
	}
	return ContentTypeMP4
}

func PutRecordingObject(ctx context.Context, bucket Bucket, key string, body []byte) error {
	contentType := recordingContentType(key)
	var err error
	for attempt := range 4 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}
		putCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err = bucket.Put(putCtx, key, body, contentType)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}
