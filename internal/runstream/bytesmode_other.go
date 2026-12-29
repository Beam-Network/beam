//go:build !unix

package runstream

import "net"

func closeDescriptor(int) {}

const holdProgramEnds = false

func duplicateDescriptor(int) (int, bool) { return -1, false }

func writeRecordTo(conn *net.UnixConn, record outRecord) error {
	_, err := conn.Write(record.data)
	return err
}

func (l *Lanes) connectLocked(seat *localSeat, message *SocketConnect) error {
	lane, err := l.senderLaneLocked(seat, message.Lane)
	if err != nil {
		return err
	}
	if lane.Mode != ModeBytes {
		return breach("connect on lane %s, a frames-mode lane (send)", lane.Name)
	}
	if err := l.checkPeerLocked(seat, lane, message.To); err != nil {
		return err
	}
	return l.blockedLocked(seat, lane.Name, message.To)
}

func (l *Lanes) drainBytes(source *remoteIn) {
	source.stream.End(CloseProtocolError)
	l.mu.Lock()
	if l.ins[source.stream.ID()] == source {
		delete(l.ins, source.stream.ID())
	}
	l.mu.Unlock()
}
