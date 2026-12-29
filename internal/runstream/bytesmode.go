package runstream

import (
	"context"
	"net"
	"sync"
	"time"
)

const bytesReturnKey uint64 = 1 << 63

type bytesConnKey struct {
	lane, local, peer string
	id                uint64
	connected         bool
}

type bytesConn struct {
	key     bytesConnKey
	conn    *net.UnixConn
	out     *OutStream
	sendKey uint64
	ctx     context.Context
	cancel  context.CancelFunc

	sentLast, gotLast, broken bool
	closed                    bool

	held *heldEnd
}

type heldEnd struct {
	once sync.Once
	fd   int
}

const programEndHold = 10 * time.Second

func holdEnd(program int) *heldEnd {
	if !holdProgramEnds {
		return nil
	}
	fd, ok := duplicateDescriptor(program)
	if !ok {
		return nil
	}
	held := &heldEnd{fd: fd}
	time.AfterFunc(programEndHold, held.release)
	return held
}

func (h *heldEnd) release() {
	if h == nil {
		return
	}
	h.once.Do(func() { closeDescriptor(h.fd) })
}

func bytesOfPair(key pairKey) func(*bytesConn) bool {
	return func(c *bytesConn) bool {
		return c.key.lane == key.lane && ((c.key.local == key.from && c.key.peer == key.to) || (c.key.local == key.to && c.key.peer == key.from))
	}
}

func (l *Lanes) closeBytesLocked(match func(*bytesConn) bool) {
	for _, c := range l.bytesConns {
		if match(c) {
			l.closeBytesConnLocked(c)
		}
	}
}

func (l *Lanes) closeBytesConnLocked(c *bytesConn) {
	if c.closed {
		return
	}
	c.closed = true
	c.held.release()
	c.cancel()
	_ = c.conn.Close()
	if l.bytesConns[c.key] == c {
		delete(l.bytesConns, c.key)
	}
	if !c.key.connected {
		l.bytesEnded[c.key] = true
	}
}
