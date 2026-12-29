package modelcache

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

const leasePoll = 100 * time.Millisecond

var errLeaseBusy = errors.New("the folder is in use")

var leaseTable = struct {
	sync.Mutex
	shared    map[string]int
	exclusive map[string]bool
}{shared: map[string]int{}, exclusive: map[string]bool{}}

func (c *Cache) leasePath(directory string) string {
	digest := sha256.Sum256([]byte(directory))
	return filepath.Join(c.root, usesFolder, hex.EncodeToString(digest[:16])+".lock")
}

func (c *Cache) lease(ctx context.Context, directory string, exclusive bool) (func(), error) {
	path := c.leasePath(directory)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	for {
		release, err := tryLease(path, exclusive)
		if err == nil || exclusive || !errors.Is(err, errLeaseBusy) {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(leasePoll):
		}
	}
}

func tryLease(path string, exclusive bool) (func(), error) {
	leaseTable.Lock()
	defer leaseTable.Unlock()
	if leaseTable.exclusive[path] || (exclusive && leaseTable.shared[path] > 0) {
		return nil, errLeaseBusy
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	locked, err := tryLock(file, exclusive)
	if err != nil || !locked {
		_ = file.Close()
		if err == nil {
			err = errLeaseBusy
		}
		return nil, err
	}
	if exclusive {
		leaseTable.exclusive[path] = true
	} else {
		leaseTable.shared[path]++
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			leaseTable.Lock()
			defer leaseTable.Unlock()
			if exclusive {
				delete(leaseTable.exclusive, path)
			} else if leaseTable.shared[path]--; leaseTable.shared[path] <= 0 {
				delete(leaseTable.shared, path)
			}
			_ = file.Close()
		})
	}, nil
}
