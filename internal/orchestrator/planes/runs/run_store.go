package runs

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const runPlaneStateVersion = 1

type runPlaneStore struct {
	path string

	mu   sync.Mutex
	last [32]byte

	legs map[string]storedLeg

	pending map[string]*runSeat

	replay []string

	failures int
	degraded atomic.Bool
}

const runStoreFailureLimit = 3

func (r *RunConnector) writesAhead() bool {
	return r.store != nil && !r.store.degraded.Load()
}

func (r *RunConnector) Warnings() []string {
	var warnings []string
	if r.store != nil && r.store.degraded.Load() {
		warnings = append(warnings, "run plane state store "+r.store.path+" cannot be written: entries are relayed and events acknowledged without it, "+
			"and a restart cancels the seats instead of adopting them")
	}
	if r.NeedsRebuild() {
		warnings = append(warnings, "run plane state may be half-changed by a panic: it waits for a rebuild")
	}
	return warnings
}

func (r *RunConnector) OpenState(path string) error {
	if path == "" {
		return nil
	}
	store := &runPlaneStore{path: path, legs: map[string]storedLeg{}}
	state, err := store.load()
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.store = store
	r.restoreLocked(state)
	r.mu.Unlock()

	r.adoptRecords()
	return nil
}

func (s *runPlaneStore) load() (runPlaneState, error) {
	encoded, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
			return runPlaneState{}, err
		}
		return runPlaneState{Version: runPlaneStateVersion}, nil
	}
	if err != nil {
		return runPlaneState{}, err
	}
	var state runPlaneState
	problem := json.Unmarshal(encoded, &state)
	if problem == nil && state.Version != runPlaneStateVersion {
		problem = fmt.Errorf("unsupported version %d", state.Version)
	}
	if problem != nil {

		aside := fmt.Sprintf("%s.unreadable-%d", s.path, time.Now().Unix())
		if err := os.Rename(s.path, aside); err != nil {
			return runPlaneState{}, fmt.Errorf("run plane state %s is unreadable (%v) and cannot be moved aside: %w", s.path, problem, err)
		}
		log.Printf("ERROR run plane state %s is unreadable (%v): moved to %s; the plane starts from the dispatch records", s.path, problem, aside)
		return runPlaneState{Version: runPlaneStateVersion}, nil
	}
	s.mu.Lock()
	s.last = sha256.Sum256(encoded)
	s.mu.Unlock()
	return state, nil
}

func (r *RunConnector) persist() {
	store := r.store
	if store == nil || r.life.rebuild.Load() {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	r.mu.Lock()

	if r.life.rebuild.Load() {
		r.mu.Unlock()
		return
	}
	state, marks := r.snapshotLocked(store)
	r.mu.Unlock()
	encoded, err := json.Marshal(state)
	if err != nil {
		log.Printf("encode run plane state: %v", err)
		return
	}
	if digest := sha256.Sum256(encoded); digest != store.last {
		if err := writeAtomic(store.path, encoded); err != nil {
			store.failures++
			if store.failures >= runStoreFailureLimit && !store.degraded.Swap(true) {
				log.Printf("ERROR run plane state %s: %d writes failed in a row (%v): relaying and acknowledging without it", store.path, store.failures, err)
			} else {
				log.Printf("write run plane state: %v", err)
			}
			return
		}
		store.last = digest
	}
	store.failures = 0
	if store.degraded.Swap(false) {
		log.Printf("run plane state %s written again: write-ahead resumed", store.path)
	}
	r.mu.Lock()
	marks.apply()
	r.mu.Unlock()
}

func writeAtomic(path string, data []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".run-plane-*.tmp")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

type writtenMarks struct {
	entries  map[*runEntry]string
	handled  map[*runSeat]int64
	receipts map[*exchangeSession]int64
}

func (m writtenMarks) apply() {
	for entry, hash := range m.entries {
		if entry.item.BodyHash == hash {
			entry.persisted = true
		}
	}
	for seat, handled := range m.handled {
		seat.persistedHandled = max(seat.persistedHandled, handled)
	}
	for session, through := range m.receipts {
		session.persistedThrough = max(session.persistedThrough, through)
	}
}
