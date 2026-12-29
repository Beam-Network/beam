//go:build unix

package runstream

import (
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

const holdProgramEnds = runtime.GOOS == "darwin"

func duplicateDescriptor(fd int) (int, bool) {
	copied, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	return copied, err == nil
}

func closeDescriptor(fd int) {
	if fd >= 0 {
		_ = syscall.Close(fd)
	}
}

func writeRecordTo(conn *net.UnixConn, record outRecord) error {
	data := record.data
	if record.fd >= 0 {
		written, _, err := conn.WriteMsgUnix(data, syscall.UnixRights(record.fd), nil)
		closeDescriptor(record.fd)
		if err != nil {
			return err
		}
		data = data[written:]
	}
	for len(data) > 0 {
		written, err := conn.Write(data)
		if err != nil {
			return err
		}
		data = data[written:]
	}
	return nil
}

func socketPair() (*net.UnixConn, int, error) {

	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, -1, err
	}
	file := os.NewFile(uintptr(fds[0]), "seat-bytes")
	conn, err := net.FileConn(file)
	file.Close()
	if err != nil {
		closeDescriptor(fds[1])
		return nil, -1, err
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		closeDescriptor(fds[1])
		return nil, -1, errors.New("runstream: a socket pair end is not a unix connection")
	}
	return unix, fds[1], nil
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
	to := message.To
	if !l.inPairSetLocked(lane.Name, seat.id, to) {
		return l.blockedLocked(seat, lane.Name, to)
	}
	peer := l.local[to]
	if peer == nil {
		return l.connectRemoteLocked(seat, lane, to)
	}
	if peer.conn == nil {
		return l.blockedLocked(seat, lane.Name, to)
	}
	forward := l.openPairLocked(lane, seat.id, to)
	if forward == nil {
		return l.blockedLocked(seat, lane.Name, to)
	}
	reverse := l.pairs[pairKey{lane.Name, to, seat.id}]
	if reverse == nil {
		reverse = l.newPairLocked(lane, to, seat.id, true)
	}
	hostA, programA, err := socketPair()
	if err != nil {
		return l.blockedLocked(seat, lane.Name, to)
	}
	hostB, programB, err := socketPair()
	if err != nil {
		hostA.Close()
		closeDescriptor(programA)
		return l.blockedLocked(seat, lane.Name, to)
	}
	l.connections++
	key := l.connections
	forward.conns = append(forward.conns, hostA, hostB)
	reverse.conns = append(reverse.conns, hostA, hostB)
	heldA, heldB := holdEnd(programA), holdEnd(programB)
	seat.sendLocked(&SocketConnected{Type: SocketConnectedType, Lane: lane.Name, To: to, Key: FormatRoutingKey(key)}, nil, programA)
	peer.sendLocked(&SocketAccepted{Type: SocketAcceptedType, Lane: lane.Name, From: seat.id, Key: FormatRoutingKey(key)}, nil, programB)
	go l.carryBytes(forward, key, hostA, hostB, heldA)
	go l.carryBytes(reverse, key, hostB, hostA, heldB)
	return nil
}

func (l *Lanes) carryBytes(pair *inPair, key uint64, source, destination *net.UnixConn, held *heldEnd) {
	defer held.release()
	buffer := make([]byte, pair.lane.FrameMaxBytes)
	for {
		read, err := source.Read(buffer)
		if read > 0 {
			held.release()
			payload := append([]byte(nil), buffer[:read]...)
			l.mu.Lock()
			if pair.closed {
				l.mu.Unlock()
				break
			}
			seq, acceptErr := l.acceptLocked(pair, &keptFrame{key: key, payload: payload}, false, false)
			l.mu.Unlock()
			if acceptErr != nil {
				break
			}
			if _, err := destination.Write(payload); err != nil {
				break
			}
			l.mu.Lock()
			l.consumedLocked(pair, seq, read)
			l.mu.Unlock()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				l.mu.Lock()
				if !pair.closed {
					if seq, acceptErr := l.acceptLocked(pair, &keptFrame{key: key}, false, true); acceptErr == nil {
						l.consumedLocked(pair, seq, 0)
					}
				}
				l.mu.Unlock()
				_ = destination.CloseWrite()
				return
			}
			break
		}
	}
	_ = source.Close()
	_ = destination.Close()
}
