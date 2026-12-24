package sfu

import (
	"net"
	"sync"
	"sync/atomic"
)

const (
	sendBatchMax   = 64
	sendQueueMax   = 1024
	sendBufferSize = 2048
)

type batchConn struct {
	*net.UDPConn
	holders atomic.Int32

	mu    sync.Mutex
	queue []queuedDatagram

	sendMu  sync.Mutex
	writer  batchWriter
	sending []queuedDatagram
}

type queuedDatagram struct {
	buf  *[]byte
	addr net.Addr
}

var datagramPool = sync.Pool{New: func() any {
	buf := make([]byte, 0, sendBufferSize)
	return &buf
}}

func newBatchConn(conn *net.UDPConn) *batchConn {
	return &batchConn{UDPConn: conn, writer: newBatchWriter(conn)}
}

func (c *batchConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.holders.Load() == 0 || len(b) > sendBufferSize {
		return c.UDPConn.WriteTo(b, addr)
	}
	buf := datagramPool.Get().(*[]byte)
	*buf = append((*buf)[:0], b...)
	c.mu.Lock()
	c.queue = append(c.queue, queuedDatagram{buf: buf, addr: addr})
	full := len(c.queue) >= sendQueueMax
	c.mu.Unlock()
	if full || c.holders.Load() == 0 {
		c.flush()
	}
	return len(b), nil
}

func (c *batchConn) hold() {
	if c != nil {
		c.holders.Add(1)
	}
}

func (c *batchConn) release() {
	if c != nil {
		c.holders.Add(-1)
		c.flush()
	}
}

func (c *batchConn) flush() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	for {
		c.mu.Lock()
		batch := c.queue
		c.queue = c.sending[:0]
		c.mu.Unlock()
		c.sending = batch
		if len(batch) == 0 {
			return
		}
		c.writer.write(batch)
		for index := range batch {
			datagramPool.Put(batch[index].buf)
			batch[index] = queuedDatagram{}
		}
	}
}
