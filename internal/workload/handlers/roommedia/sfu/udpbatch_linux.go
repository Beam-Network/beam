//go:build linux

package sfu

import (
	"net"

	"golang.org/x/net/ipv6"
)

type batchWriter struct {
	conn     *ipv6.PacketConn
	messages []ipv6.Message
}

func newBatchWriter(conn *net.UDPConn) batchWriter {
	messages := make([]ipv6.Message, sendBatchMax)
	for index := range messages {
		messages[index].Buffers = make([][]byte, 1)
	}
	return batchWriter{conn: ipv6.NewPacketConn(conn), messages: messages}
}

func (w *batchWriter) write(batch []queuedDatagram) {
	for len(batch) > 0 {
		count := min(len(batch), sendBatchMax)
		messages := w.messages[:count]
		for index := range messages {
			messages[index].Buffers[0] = *batch[index].buf
			messages[index].Addr = batch[index].addr
		}
		sent, err := w.conn.WriteBatch(messages, 0)
		if err != nil || sent <= 0 {
			sent = max(sent, 0) + 1
		}
		for index := range messages {
			messages[index].Buffers[0], messages[index].Addr = nil, nil
		}
		batch = batch[min(sent, count):]
	}
}
