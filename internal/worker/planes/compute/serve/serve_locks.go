package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var errServeLockBusy = errors.New("held by another seat of this Worker")

const serveLockPoll = 250 * time.Millisecond

var serveProcessLocks sync.Map

func LockServeKey(ctx context.Context, directory, key string, wait bool) (func(), error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(key))
	path := filepath.Join(directory, hex.EncodeToString(digest[:16])+".lock")
	value, _ := serveProcessLocks.LoadOrStore(path, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	retry := func() error {
		if !wait {
			return errServeLockBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(serveLockPoll):
			return nil
		}
	}
	for !mutex.TryLock() {
		if err := retry(); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mutex.Unlock()
		return nil, err
	}
	for {
		locked, err := tryFlock(file)
		if err != nil {
			_ = file.Close()
			mutex.Unlock()
			return nil, err
		}
		if locked {
			break
		}
		if err := retry(); err != nil {
			_ = file.Close()
			mutex.Unlock()
			return nil, err
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = file.Close()
			mutex.Unlock()
		})
	}, nil
}
