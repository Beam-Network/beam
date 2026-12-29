package roomworkload

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

type MemoryStore[D, U, I, C, P, R any] struct {
	mu        sync.RWMutex
	records   map[string]Record[D, U, I, C, P, R]
	workloads map[string]workloadLocation
}

type workloadLocation struct {
	definitionID string
	unitID       string
}

const maxRetainedDeliveredWorkloads = 256

func NewMemoryStore[D, U, I, C, P, R any]() *MemoryStore[D, U, I, C, P, R] {
	return &MemoryStore[D, U, I, C, P, R]{records: make(map[string]Record[D, U, I, C, P, R]),
		workloads: make(map[string]workloadLocation)}
}

func (s *MemoryStore[D, U, I, C, P, R]) Get(key string) (Record[D, U, I, C, P, R], bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.records[key]
	return cloneRecord(value), ok
}

func (s *MemoryStore[D, U, I, C, P, R]) Put(value Record[D, U, I, C, P, R]) error {
	if value.Definition.ID == "" {
		return errors.New("room workload definition id is required")
	}
	s.mu.Lock()
	if previous, exists := s.records[value.Definition.ID]; exists {
		removeWorkloadIndex(s.workloads, previous)
	}
	s.records[value.Definition.ID] = cloneRecord(value)
	indexWorkloads(s.workloads, value)
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore[D, U, I, C, P, R]) FindByWorkload(key string) (Record[D, U, I, C, P, R], string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return lookupWorkload(s.records, s.workloads, key)
}

func (s *MemoryStore[D, U, I, C, P, R]) List() []Record[D, U, I, C, P, R] {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sortedRecords(s.records)
}

type FileStore[D, U, I, C, P, R any] struct {
	mu         sync.RWMutex
	path       string
	records    map[string]Record[D, U, I, C, P, R]
	workloads  map[string]workloadLocation
	operations int
	compacting bool
}

type fileSnapshot[D, U, I, C, P, R any] struct {
	Version int                                 `json:"version"`
	Records map[string]Record[D, U, I, C, P, R] `json:"records"`
}

func OpenFileStore[D, U, I, C, P, R any](path string) (*FileStore[D, U, I, C, P, R], error) {
	if path == "" {
		return nil, errors.New("room workload state path is required")
	}
	store := &FileStore[D, U, I, C, P, R]{path: path, records: make(map[string]Record[D, U, I, C, P, R]),
		workloads: make(map[string]workloadLocation)}
	encoded, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		return store, store.replayJournal()
	}
	if err != nil {
		return nil, err
	}
	var snapshot fileSnapshot[D, U, I, C, P, R]
	if err := json.Unmarshal(encoded, &snapshot); err != nil {
		return nil, err
	}
	if snapshot.Version != 1 {
		return nil, errors.New("unsupported room workload state version")
	}
	if snapshot.Records != nil {
		store.records = snapshot.Records
	}
	return store, store.replayJournal()
}

func (s *FileStore[D, U, I, C, P, R]) Get(key string) (Record[D, U, I, C, P, R], bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.records[key]
	return cloneRecord(value), ok
}

func (s *FileStore[D, U, I, C, P, R]) FindByWorkload(key string) (Record[D, U, I, C, P, R], string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return lookupWorkload(s.records, s.workloads, key)
}

func (s *FileStore[D, U, I, C, P, R]) Put(value Record[D, U, I, C, P, R]) error {
	if value.Definition.ID == "" {
		return errors.New("room workload definition id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.records[value.Definition.ID]
	s.records[value.Definition.ID] = cloneRecord(value)
	if err := s.appendLocked(value); err != nil {
		if existed {
			s.records[value.Definition.ID] = previous
		} else {
			delete(s.records, value.Definition.ID)
		}
		return err
	}
	if existed {
		removeWorkloadIndex(s.workloads, previous)
	}
	indexWorkloads(s.workloads, value)
	before := len(s.records)
	s.records = compactDeliveredWorkloads(s.records, maxRetainedDeliveredWorkloads)
	if len(s.records) != before {
		s.rebuildIndex()
	}
	if s.operations >= roomCompactionOperations && !s.compacting {
		s.startCompactionLocked()
	}
	return nil
}

func indexWorkloads[D, U, I, C, P, R any](index map[string]workloadLocation, value Record[D, U, I, C, P, R]) {
	for unitID, attempt := range value.Attempts {
		if attempt.WorkloadKey != "" {
			index[attempt.WorkloadKey] = workloadLocation{definitionID: value.Definition.ID, unitID: unitID}
		}
	}
}

func removeWorkloadIndex[D, U, I, C, P, R any](index map[string]workloadLocation, value Record[D, U, I, C, P, R]) {
	for _, attempt := range value.Attempts {
		delete(index, attempt.WorkloadKey)
	}
}

func lookupWorkload[D, U, I, C, P, R any](records map[string]Record[D, U, I, C, P, R],
	index map[string]workloadLocation, key string) (Record[D, U, I, C, P, R], string, bool) {
	location, found := index[key]
	if found {
		record, exists := records[location.definitionID]
		if exists && record.Attempts[location.unitID].WorkloadKey == key {
			return cloneRecord(record), location.unitID, true
		}
	}
	var zero Record[D, U, I, C, P, R]
	return zero, "", false
}

func (s *FileStore[D, U, I, C, P, R]) List() []Record[D, U, I, C, P, R] {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sortedRecords(s.records)
}

func (s *FileStore[D, U, I, C, P, R]) rebuildIndex() {
	s.workloads = make(map[string]workloadLocation)
	for _, record := range s.records {
		indexWorkloads(s.workloads, record)
	}
}

func compactDeliveredWorkloads[D, U, I, C, P, R any](records map[string]Record[D, U, I, C, P, R], limit int) map[string]Record[D, U, I, C, P, R] {
	terminal := make([]string, 0)
	for key, record := range records {
		if !record.UpstreamDelivered {
			continue
		}
		allTerminal := true
		for _, attempt := range record.Attempts {
			if attempt.State != AttemptCompleted && attempt.State != AttemptFailed && attempt.State != AttemptCancelled {
				allTerminal = false
				break
			}
		}
		if allTerminal {
			terminal = append(terminal, key)
		}
	}
	limit = max(0, limit)
	if len(terminal) <= limit {
		return records
	}
	sort.Slice(terminal, func(i, j int) bool {
		left, right := records[terminal[i]], records[terminal[j]]
		if left.UpdatedAt.Equal(right.UpdatedAt) {
			return terminal[i] > terminal[j]
		}
		return left.UpdatedAt.After(right.UpdatedAt)
	})
	compacted := make(map[string]Record[D, U, I, C, P, R], len(records)-(len(terminal)-limit))
	for key, record := range records {
		compacted[key] = record
	}
	for _, key := range terminal[limit:] {
		delete(compacted, key)
	}
	return compacted
}

func cloneRecord[D, U, I, C, P, R any](value Record[D, U, I, C, P, R]) Record[D, U, I, C, P, R] {
	encoded, _ := json.Marshal(value)
	var result Record[D, U, I, C, P, R]
	_ = json.Unmarshal(encoded, &result)
	return result
}

func sortedRecords[D, U, I, C, P, R any](values map[string]Record[D, U, I, C, P, R]) []Record[D, U, I, C, P, R] {
	result := make([]Record[D, U, I, C, P, R], 0, len(values))
	for _, value := range values {
		result = append(result, cloneRecord(value))
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result
}
