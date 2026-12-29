package evidence

import (
	"bufio"
	"bytes"
	"container/heap"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
)

const journalVersion = 2
const legacyJournalVersion = 1
const maxRetainedAcknowledgedReceipts = 256
const receiptJournalCompactionOperations = 4096

var ErrReceiptNotFound = errors.New("receipt not found")

type JournalRecord struct {
	Receipt        Receipt   `json:"receipt"`
	AcknowledgedAt time.Time `json:"acknowledged_at,omitempty"`
}

type Journal interface {
	Put(Receipt) (bool, error)
	Acknowledge(string, time.Time) error
	Get(string) (JournalRecord, error)
	Pending() []Receipt
	Records() []JournalRecord
}

type memoryJournal struct {
	mu      sync.RWMutex
	records map[string]JournalRecord
}

func NewMemoryJournal() Journal {
	return &memoryJournal{records: make(map[string]JournalRecord)}
}

func (j *memoryJournal) Put(receipt Receipt) (bool, error) {
	if err := receipt.Verify(); err != nil {
		return false, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if existing, ok := j.records[receipt.ReceiptID]; ok {
		if !sameReceipt(existing.Receipt, receipt) {
			return false, errors.New("receipt id conflicts with existing journal record")
		}
		return false, nil
	}
	j.records[receipt.ReceiptID] = JournalRecord{Receipt: receipt}
	return true, nil
}

func (j *memoryJournal) Acknowledge(receiptID string, at time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	record, ok := j.records[receiptID]
	if !ok {
		return ErrReceiptNotFound
	}
	if record.AcknowledgedAt.IsZero() {
		record.AcknowledgedAt = at.UTC()
		j.records[receiptID] = record
	}
	return nil
}

func (j *memoryJournal) Get(receiptID string) (JournalRecord, error) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	record, ok := j.records[receiptID]
	if !ok {
		return JournalRecord{}, ErrReceiptNotFound
	}
	return cloneJournalRecord(record), nil
}

func (j *memoryJournal) Pending() []Receipt {
	j.mu.RLock()
	defer j.mu.RUnlock()
	var receipts []Receipt
	for _, record := range j.records {
		if record.AcknowledgedAt.IsZero() {
			receipts = append(receipts, record.Receipt)
		}
	}
	sortReceipts(receipts)
	return receipts
}

func (j *memoryJournal) Records() []JournalRecord {
	j.mu.RLock()
	defer j.mu.RUnlock()
	records := make([]JournalRecord, 0, len(j.records))
	for _, record := range j.records {
		records = append(records, cloneJournalRecord(record))
	}
	sort.Slice(records, func(i, k int) bool { return records[i].Receipt.ReceiptID < records[k].Receipt.ReceiptID })
	return records
}

type fileSnapshot struct {
	Version int                      `json:"version"`
	Records map[string]JournalRecord `json:"records"`
}

type journalHeader struct {
	Version int `json:"version"`
}

type journalFrame struct {
	Operation      string         `json:"operation"`
	Record         *JournalRecord `json:"record,omitempty"`
	ReceiptID      string         `json:"receipt_id,omitempty"`
	AcknowledgedAt time.Time      `json:"acknowledged_at,omitempty"`
}

type acknowledgement struct {
	receiptID string
	at        time.Time
}

type acknowledgementHeap []acknowledgement

func (values acknowledgementHeap) Len() int { return len(values) }
func (values acknowledgementHeap) Less(i, k int) bool {
	if values[i].at.Equal(values[k].at) {
		return values[i].receiptID < values[k].receiptID
	}
	return values[i].at.Before(values[k].at)
}
func (values acknowledgementHeap) Swap(i, k int) { values[i], values[k] = values[k], values[i] }
func (values *acknowledgementHeap) Push(value any) {
	*values = append(*values, value.(acknowledgement))
}
func (values *acknowledgementHeap) Pop() any {
	old := *values
	value := old[len(old)-1]
	*values = old[:len(old)-1]
	return value
}

type FileJournal struct {
	mu                        sync.RWMutex
	path                      string
	records                   map[string]JournalRecord
	acknowledged              acknowledgementHeap
	initialized               bool
	operationsSinceCompaction int
	sequence                  uint64
	compactionRunning         bool
}

func OpenFileJournal(path string) (*FileJournal, error) {
	if path == "" {
		return nil, errors.New("receipt journal path is required")
	}
	journal := &FileJournal{path: path, records: make(map[string]JournalRecord)}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		return journal, nil
	}
	if err != nil {
		return nil, err
	}
	var header journalHeader
	firstLine := data
	if index := bytes.IndexByte(data, '\n'); index >= 0 {
		firstLine = data[:index]
	}
	if err := json.Unmarshal(firstLine, &header); err != nil {
		return nil, fmt.Errorf("decode receipt journal header: %w", err)
	}
	switch header.Version {
	case legacyJournalVersion:
		var snapshot fileSnapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			return nil, fmt.Errorf("decode legacy receipt journal: %w", err)
		}
		journal.records = snapshot.Records
		if err := journal.validateAndIndexLocked(); err != nil {
			return nil, err
		}
		if err := journal.persistLocked(); err != nil {
			return nil, fmt.Errorf("migrate receipt journal: %w", err)
		}
	case journalVersion:
		if err := journal.replayLocked(data); err != nil {
			return nil, err
		}
		journal.initialized = true
	default:
		return nil, fmt.Errorf("unsupported receipt journal version %d", header.Version)
	}
	return journal, nil
}

func (j *FileJournal) Put(receipt Receipt) (bool, error) {
	if err := receipt.Verify(); err != nil {
		return false, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if existing, ok := j.records[receipt.ReceiptID]; ok {
		if !sameReceipt(existing.Receipt, receipt) {
			return false, errors.New("receipt id conflicts with existing journal record")
		}
		return false, nil
	}
	j.records[receipt.ReceiptID] = JournalRecord{Receipt: receipt}
	if err := j.appendLocked(journalFrame{Operation: "put", Record: &JournalRecord{Receipt: receipt}}); err != nil {
		delete(j.records, receipt.ReceiptID)
		return false, err
	}
	return true, nil
}

func (j *FileJournal) Acknowledge(receiptID string, at time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	record, ok := j.records[receiptID]
	if !ok {
		return ErrReceiptNotFound
	}
	if !record.AcknowledgedAt.IsZero() {
		return nil
	}
	record.AcknowledgedAt = at.UTC()
	if err := j.appendLocked(journalFrame{Operation: "acknowledge", ReceiptID: receiptID,
		AcknowledgedAt: record.AcknowledgedAt}); err != nil {
		return err
	}
	j.records[receiptID] = record
	heap.Push(&j.acknowledged, acknowledgement{receiptID: receiptID, at: record.AcknowledgedAt})
	j.pruneAcknowledgedLocked()
	return nil
}

func (j *FileJournal) Get(receiptID string) (JournalRecord, error) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	record, ok := j.records[receiptID]
	if !ok {
		return JournalRecord{}, ErrReceiptNotFound
	}
	return cloneJournalRecord(record), nil
}

func (j *FileJournal) Pending() []Receipt {
	j.mu.RLock()
	defer j.mu.RUnlock()
	var receipts []Receipt
	for _, record := range j.records {
		if record.AcknowledgedAt.IsZero() {
			receipts = append(receipts, record.Receipt)
		}
	}
	sortReceipts(receipts)
	return receipts
}

func (j *FileJournal) Records() []JournalRecord {
	j.mu.RLock()
	defer j.mu.RUnlock()
	records := make([]JournalRecord, 0, len(j.records))
	for _, record := range j.records {
		records = append(records, cloneJournalRecord(record))
	}
	sort.Slice(records, func(i, k int) bool { return records[i].Receipt.ReceiptID < records[k].Receipt.ReceiptID })
	return records
}

func (j *FileJournal) persistLocked() error {
	compacted := compactAcknowledgedReceipts(j.records, maxRetainedAcknowledgedReceipts)
	if err := writeReceiptJournal(j.path, compacted); err != nil {
		return err
	}
	j.records = compacted
	j.rebuildAcknowledgedLocked()
	j.initialized = true
	j.operationsSinceCompaction = 0
	j.sequence++
	return nil
}

func (j *FileJournal) appendLocked(frame journalFrame) error {
	directory := filepath.Dir(j.path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	file, err := os.OpenFile(j.path, flags, 0o600)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(file)
	if !j.initialized {
		err = encoder.Encode(journalHeader{Version: journalVersion})
	}
	if err == nil {
		err = encoder.Encode(frame)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	j.initialized = true
	j.operationsSinceCompaction++
	j.sequence++
	if j.operationsSinceCompaction >= receiptJournalCompactionOperations && !j.compactionRunning {
		j.startCompactionLocked()
	}
	return nil
}

func (j *FileJournal) replayLocked(data []byte) error {
	if !bytes.HasSuffix(data, []byte{'\n'}) {
		lastNewline := bytes.LastIndexByte(data, '\n')
		if lastNewline < 0 {
			return errors.New("receipt journal header is incomplete")
		}
		data = data[:lastNewline+1]
		if err := os.Truncate(j.path, int64(len(data))); err != nil {
			return fmt.Errorf("truncate interrupted receipt journal frame: %w", err)
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	if !scanner.Scan() {
		return errors.New("receipt journal header is missing")
	}
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var frame journalFrame
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			return fmt.Errorf("decode receipt journal frame: %w", err)
		}
		switch frame.Operation {
		case "put":
			if frame.Record == nil || frame.Record.Receipt.ReceiptID == "" || !frame.Record.AcknowledgedAt.IsZero() {
				return errors.New("receipt journal contains an invalid put frame")
			}
			id := frame.Record.Receipt.ReceiptID
			if err := frame.Record.Receipt.Verify(); err != nil {
				return fmt.Errorf("verify persisted receipt %s: %w", id, err)
			}
			if existing, exists := j.records[id]; exists && !sameReceipt(existing.Receipt, frame.Record.Receipt) {
				return errors.New("receipt journal contains a conflicting receipt id")
			}
			if _, exists := j.records[id]; !exists {
				j.records[id] = cloneJournalRecord(*frame.Record)
			}
		case "acknowledge":
			record, exists := j.records[frame.ReceiptID]
			if !exists || frame.AcknowledgedAt.IsZero() {
				return errors.New("receipt journal contains an invalid acknowledgement frame")
			}
			if record.AcknowledgedAt.IsZero() {
				record.AcknowledgedAt = frame.AcknowledgedAt.UTC()
				j.records[frame.ReceiptID] = record
			}
		default:
			return fmt.Errorf("unsupported receipt journal operation %q", frame.Operation)
		}
		j.operationsSinceCompaction++
		j.sequence++
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read receipt journal: %w", err)
	}
	if err := j.validateAndIndexLocked(); err != nil {
		return err
	}
	if len(j.acknowledged) > maxRetainedAcknowledgedReceipts {
		j.pruneAcknowledgedLocked()
		return j.persistLocked()
	}
	return nil
}

func (j *FileJournal) validateAndIndexLocked() error {
	j.acknowledged = nil
	for id, record := range j.records {
		if id != record.Receipt.ReceiptID {
			return errors.New("receipt journal key does not match receipt_id")
		}
		if err := record.Receipt.Verify(); err != nil {
			return fmt.Errorf("verify persisted receipt %s: %w", id, err)
		}
		if !record.AcknowledgedAt.IsZero() {
			heap.Push(&j.acknowledged, acknowledgement{receiptID: id, at: record.AcknowledgedAt})
		}
	}
	return nil
}

func (j *FileJournal) rebuildAcknowledgedLocked() {
	j.acknowledged = nil
	for id, record := range j.records {
		if !record.AcknowledgedAt.IsZero() {
			heap.Push(&j.acknowledged, acknowledgement{receiptID: id, at: record.AcknowledgedAt})
		}
	}
}

func (j *FileJournal) pruneAcknowledgedLocked() {
	for len(j.acknowledged) > maxRetainedAcknowledgedReceipts {
		oldest := heap.Pop(&j.acknowledged).(acknowledgement)
		record, exists := j.records[oldest.receiptID]
		if exists && record.AcknowledgedAt.Equal(oldest.at) {
			delete(j.records, oldest.receiptID)
		}
	}
}

func (j *FileJournal) startCompactionLocked() {
	j.compactionRunning = true
	sequence := j.sequence
	records := make(map[string]JournalRecord, len(j.records))
	for id, record := range j.records {
		records[id] = cloneJournalRecord(record)
	}
	go func() {
		temporary, err := prepareReceiptJournal(j.path, records)
		j.mu.Lock()
		defer j.mu.Unlock()
		defer func() { j.compactionRunning = false }()
		if err != nil {
			return
		}
		defer os.Remove(temporary)
		if j.sequence != sequence {
			return
		}
		if err := replaceReceiptJournal(temporary, j.path); err != nil {
			return
		}
		j.operationsSinceCompaction = 0
	}()
}

func writeReceiptJournal(path string, records map[string]JournalRecord) error {
	temporary, err := prepareReceiptJournal(path, records)
	if err != nil {
		return err
	}
	defer os.Remove(temporary)
	return replaceReceiptJournal(temporary, path)
}

func prepareReceiptJournal(path string, records map[string]JournalRecord) (string, error) {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(directory, ".receipts-v2-*.tmp")
	if err != nil {
		return "", err
	}
	temporaryPath := temporary.Name()
	fail := func(value error) (string, error) {
		_ = temporary.Close()
		_ = os.Remove(temporaryPath)
		return "", value
	}
	if err := temporary.Chmod(0o600); err != nil {
		return fail(err)
	}
	encoder := json.NewEncoder(temporary)
	if err := encoder.Encode(journalHeader{Version: journalVersion}); err != nil {
		return fail(err)
	}
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		record := cloneJournalRecord(records[id])
		acknowledgedAt := record.AcknowledgedAt
		record.AcknowledgedAt = time.Time{}
		if err := encoder.Encode(journalFrame{Operation: "put", Record: &record}); err != nil {
			return fail(err)
		}
		if !acknowledgedAt.IsZero() {
			if err := encoder.Encode(journalFrame{Operation: "acknowledge", ReceiptID: id,
				AcknowledgedAt: acknowledgedAt}); err != nil {
				return fail(err)
			}
		}
	}
	if err := temporary.Sync(); err != nil {
		return fail(err)
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(temporaryPath)
		return "", err
	}
	return temporaryPath, nil
}

func replaceReceiptJournal(temporaryPath, path string) error {
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	directoryHandle, err := os.Open(filepath.Dir(path))
	if err == nil {
		err = directoryHandle.Sync()
		_ = directoryHandle.Close()
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	return err
}

func compactAcknowledgedReceipts(records map[string]JournalRecord, limit int) map[string]JournalRecord {
	if limit < 0 {
		limit = 0
	}
	acknowledged := make([]string, 0)
	for id, record := range records {
		if !record.AcknowledgedAt.IsZero() {
			acknowledged = append(acknowledged, id)
		}
	}
	if len(acknowledged) <= limit {
		return records
	}
	sort.Slice(acknowledged, func(i, k int) bool {
		left, right := records[acknowledged[i]], records[acknowledged[k]]
		if left.AcknowledgedAt.Equal(right.AcknowledgedAt) {
			return acknowledged[i] > acknowledged[k]
		}
		return left.AcknowledgedAt.After(right.AcknowledgedAt)
	})
	compacted := make(map[string]JournalRecord, len(records)-(len(acknowledged)-limit))
	for id, record := range records {
		compacted[id] = record
	}
	for _, id := range acknowledged[limit:] {
		delete(compacted, id)
	}
	return compacted
}

func sameReceipt(left, right Receipt) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

func cloneJournalRecord(record JournalRecord) JournalRecord {
	encoded, err := json.Marshal(record)
	if err != nil {
		return record
	}
	var cloned JournalRecord
	if json.Unmarshal(encoded, &cloned) != nil {
		return record
	}
	return cloned
}

func sortReceipts(receipts []Receipt) {
	sort.Slice(receipts, func(i, j int) bool {
		if receipts[i].IssuedAt.Equal(receipts[j].IssuedAt) {
			return receipts[i].ReceiptID < receipts[j].ReceiptID
		}
		return receipts[i].IssuedAt.Before(receipts[j].IssuedAt)
	})
}

var _ Journal = (*FileJournal)(nil)
