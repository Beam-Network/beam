package runtime

import "sync"

type offerLocks struct {
	mu    sync.Mutex
	locks map[string]*offerLock
}

type offerLock struct {
	mu   sync.Mutex
	refs int
}

func (l *offerLocks) lock(key string) func() {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*offerLock{}
	}
	held := l.locks[key]
	if held == nil {
		held = &offerLock{}
		l.locks[key] = held
	}
	held.refs++
	l.mu.Unlock()
	held.mu.Lock()
	return func() {
		held.mu.Unlock()
		l.mu.Lock()
		if held.refs--; held.refs == 0 {
			delete(l.locks, key)
		}
		l.mu.Unlock()
	}
}
