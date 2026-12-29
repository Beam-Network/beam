package runs

import (
	"bytes"
	"fmt"
	"log"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
)

type PlanePanic struct {
	Where string
	Value any
	Stack []byte

	Rebuild bool
}

func (r *RunConnector) OnPanic(handler func(PlanePanic)) {
	if handler == nil {
		r.life.onPanic.Store(nil)
		return
	}
	r.life.onPanic.Store(&handler)
}

func (r *RunConnector) NeedsRebuild() bool { return r.life.rebuild.Load() }

func (r *RunConnector) contain(where string) {
	if value := recover(); value != nil {
		r.contained(where, value, debug.Stack())
	}
}

func (r *RunConnector) containErr(where string, err *error) {
	if value := recover(); value != nil {
		r.contained(where, value, debug.Stack())
		*err = fmt.Errorf("run plane %s panicked: %v", where, value)
	}
}

func (r *RunConnector) goSafe(where string, fn func()) {
	go func() {
		defer r.contain(where)
		fn()
	}()
}

func (r *RunConnector) contained(where string, value any, stack []byte) {

	held := r.mu.releaseIfOwned(func() { r.life.rebuild.Store(true) })
	if poisoned, at := r.mu.takePoison(); poisoned {

		held, stack = true, at
	}
	report := PlanePanic{Where: where, Value: value, Stack: stack, Rebuild: held}
	if held {
		r.life.rebuild.Store(true)
		log.Printf("run plane %s panicked holding its state lock (rebuild needed): %v\n%s", where, value, stack)
	} else {
		log.Printf("run plane %s panicked: %v\n%s", where, value, stack)
	}
	if handler := r.life.onPanic.Load(); handler != nil {
		(*handler)(report)
		return
	}
	if held {
		r.scheduleRebuild()
	}
}

type planeMutex struct {
	mu    sync.Mutex
	owner atomic.Int64

	poisonMu sync.Mutex
	poisoned map[int64][]byte

	onPanic func()
}

func (m *planeMutex) Lock() {

	id := goroutineID()
	m.mu.Lock()
	m.owner.Store(id)
}

func (m *planeMutex) Unlock() {
	if value := recover(); value != nil {
		m.poisonMu.Lock()
		if m.poisoned == nil {
			m.poisoned = map[int64][]byte{}
		}
		m.poisoned[goroutineID()] = debug.Stack()
		m.poisonMu.Unlock()
		if m.onPanic != nil {
			m.onPanic()
		}
		m.owner.Store(0)
		m.mu.Unlock()
		panic(value)
	}
	m.owner.Store(0)
	m.mu.Unlock()
}

func (m *planeMutex) releaseIfOwned(held func()) bool {
	if id := goroutineID(); id != 0 && m.owner.Load() == id {
		held()
		m.owner.Store(0)
		m.mu.Unlock()
		return true
	}
	return false
}

func (m *planeMutex) takePoison() (bool, []byte) {
	id := goroutineID()
	m.poisonMu.Lock()
	defer m.poisonMu.Unlock()
	stack, poisoned := m.poisoned[id]
	delete(m.poisoned, id)
	return poisoned, stack
}

func goroutineID() int64 {
	var buffer [64]byte
	line := buffer[:runtime.Stack(buffer[:], false)]
	line = bytes.TrimPrefix(line, []byte("goroutine "))
	if end := bytes.IndexByte(line, ' '); end > 0 {
		line = line[:end]
	}
	id, err := strconv.ParseInt(string(line), 10, 64)
	if err != nil {
		return 0
	}
	return id
}
