//go:build !linux

package sfu

import "net"

type batchWriter struct {
	conn *net.UDPConn
}

func newBatchWriter(conn *net.UDPConn) batchWriter { return batchWriter{conn: conn} }

func (w *batchWriter) write(batch []queuedDatagram) {
	for _, datagram := range batch {
		_, _ = w.conn.WriteTo(*datagram.buf, datagram.addr)
	}
}
