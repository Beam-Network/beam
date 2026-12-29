package roomworkload

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
)

const roomCompactionOperations = 256

type roomFrame[D, U, I, C, P, R any] struct {
	Record Record[D, U, I, C, P, R] `json:"record"`
}

func (s *FileStore[D, U, I, C, P, R]) replayJournal() error {
	data, err := os.ReadFile(s.path + ".wal")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		end := bytes.LastIndexByte(data, '\n') + 1
		data = data[:end]
		if err := os.Truncate(s.path+".wal", int64(end)); err != nil {
			return err
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	for scanner.Scan() {
		var frame roomFrame[D, U, I, C, P, R]
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			return fmt.Errorf("decode room workload journal: %w", err)
		}
		if frame.Record.Definition.ID == "" {
			return errors.New("room journal identity is missing")
		}
		s.records[frame.Record.Definition.ID] = frame.Record
		s.operations++
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	s.records = compactDeliveredWorkloads(s.records, maxRetainedDeliveredWorkloads)
	s.rebuildIndex()
	return nil
}

func (s *FileStore[D, U, I, C, P, R]) appendLocked(record Record[D, U, I, C, P, R]) error {
	path := s.path + ".wal"
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	if err = json.NewEncoder(file).Encode(roomFrame[D, U, I, C, P, R]{Record: record}); err == nil {
		err = file.Sync()
	}
	if err != nil {
		_ = file.Truncate(info.Size())
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if info.Size() == 0 {
		handle, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		err = handle.Sync()
		_ = handle.Close()
		if err != nil {
			return err
		}
	}
	s.operations++
	return nil
}

func (s *FileStore[D, U, I, C, P, R]) startCompactionLocked() {
	info, err := os.Stat(s.path + ".wal")
	if err != nil {
		return
	}
	s.compacting = true
	offset, operations := info.Size(), s.operations
	records := maps.Clone(s.records)
	go func() {
		temporary, err := prepareRoomSnapshot(s.path, records)
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() { s.compacting = false }()
		if err != nil {
			return
		}
		defer os.Remove(temporary)

		if err := replaceRoomSnapshot(temporary, s.path); err != nil {
			return
		}
		if err := compactRoomJournal(s.path+".wal", offset); err != nil {
			return
		}
		s.operations -= operations
	}()
}

func prepareRoomSnapshot[D, U, I, C, P, R any](path string, records map[string]Record[D, U, I, C, P, R]) (string, error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".room-workloads-*.tmp")
	if err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		_ = temporary.Close()
		_ = os.Remove(temporary.Name())
		return "", err
	}
	if err := temporary.Chmod(0o600); err != nil {
		return fail(err)
	}
	if err := json.NewEncoder(temporary).Encode(fileSnapshot[D, U, I, C, P, R]{Version: 1, Records: records}); err != nil {
		return fail(err)
	}
	if err := temporary.Sync(); err != nil {
		return fail(err)
	}
	if err := temporary.Close(); err != nil {
		return fail(err)
	}
	return temporary.Name(), nil
}

func compactRoomJournal(path string, offset int64) error {
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer source.Close()
	if _, err := source.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".room-workloads-wal-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	_, err = io.Copy(temporary, source)
	if err == nil {
		err = temporary.Sync()
	}
	closeErr := temporary.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	_ = source.Close()
	return replaceRoomSnapshot(temporary.Name(), path)
}

func replaceRoomSnapshot(temporary, path string) error {
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err == nil {
		err = directory.Sync()
		_ = directory.Close()
	}
	return err
}
