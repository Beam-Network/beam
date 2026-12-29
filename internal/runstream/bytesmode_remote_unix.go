//go:build unix

package runstream

import (
	"context"
	"errors"
	"net"
)

func (l *Lanes) connectRemoteLocked(seat *localSeat, lane *LaneSpec, to string) error {
	out := l.outLocked(lane, seat.id, to)
	if out == nil {
		return l.blockedLocked(seat, lane.Name, to)
	}
	host, program, err := socketPair()
	if err != nil {
		return l.blockedLocked(seat, lane.Name, to)
	}
	l.connections++
	id := l.connections
	c := l.newBytesConnLocked(bytesConnKey{lane: lane.Name, local: seat.id, peer: to, id: id, connected: true}, host, out, id)
	c.held = holdEnd(program)
	seat.sendLocked(&SocketConnected{Type: SocketConnectedType, Lane: lane.Name, To: to, Key: FormatRoutingKey(id)}, nil, program)
	go l.pumpBytes(c, lane)
	return nil
}

func (l *Lanes) newBytesConnLocked(key bytesConnKey, host *net.UnixConn, out *OutStream, sendKey uint64) *bytesConn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &bytesConn{key: key, conn: host, out: out, sendKey: sendKey, ctx: ctx, cancel: cancel}
	l.bytesConns[key] = c
	return c
}

func (l *Lanes) pumpBytes(c *bytesConn, lane *LaneSpec) {
	buffer := make([]byte, lane.FrameMaxBytes)
	for {
		read, err := c.conn.Read(buffer)
		if read > 0 {

			c.held.release()
			if _, sendErr := c.out.Send(c.ctx, Frame{Key: c.sendKey, Payload: append([]byte(nil), buffer[:read]...)}); sendErr != nil {
				l.closeBytes(c)
				return
			}
		}
		if err == nil {
			continue
		}
		l.mu.Lock()
		closed := c.closed
		l.mu.Unlock()
		if closed || errors.Is(err, net.ErrClosed) {
			return
		}
		if _, sendErr := c.out.Send(c.ctx, Frame{Key: c.sendKey, Last: true}); sendErr != nil {
			l.closeBytes(c)
			return
		}
		l.mu.Lock()
		c.sentLast = true
		done := c.gotLast
		l.mu.Unlock()
		if done {
			l.closeBytes(c)
		}
		return
	}
}

func (l *Lanes) drainBytes(source *remoteIn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-l.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		delivery, err := source.stream.Recv(ctx)
		if err != nil {
			break
		}
		if delivery.Lost != nil {
			l.mu.Lock()
			l.closeBytesLocked(bytesOfPair(source.key))
			l.mu.Unlock()
			continue
		}
		l.deliverBytes(source, delivery.Header, delivery.Payload)
	}
	l.mu.Lock()
	if l.ins[source.stream.ID()] == source {
		delete(l.ins, source.stream.ID())
	}
	l.closeBytesLocked(bytesOfPair(source.key))
	l.mu.Unlock()
}

func (l *Lanes) deliverBytes(source *remoteIn, header FrameHeader, payload []byte) {
	key := bytesConnKey{lane: source.key.lane, local: source.key.to, peer: source.key.from, id: header.Key &^ bytesReturnKey, connected: header.Key&bytesReturnKey != 0}
	l.mu.Lock()
	c := l.bytesConns[key]
	if c == nil {
		if key.connected || l.bytesEnded[key] || l.closed {
			l.mu.Unlock()
			return
		}
		if c = l.acceptBytesLocked(key); c == nil {
			l.bytesEnded[key] = true
			l.mu.Unlock()
			return
		}
	}
	conn, broken := c.conn, c.broken
	l.mu.Unlock()
	if len(payload) > 0 && !broken {
		if _, err := conn.Write(payload); err != nil {
			l.mu.Lock()
			c.broken = true
			l.mu.Unlock()
		}
	}
	if header.Flags&FlagLast == 0 {
		return
	}
	_ = conn.CloseWrite()
	l.mu.Lock()
	c.gotLast = true
	done := c.sentLast
	l.mu.Unlock()
	if done {
		l.closeBytes(c)
	}
}

func (l *Lanes) acceptBytesLocked(key bytesConnKey) *bytesConn {
	seat, lane := l.local[key.local], l.lanes[key.lane]
	if seat == nil || seat.conn == nil || lane == nil {
		return nil
	}
	out := l.outLocked(lane, key.local, key.peer)
	if out == nil {
		return nil
	}
	host, program, err := socketPair()
	if err != nil {
		return nil
	}
	c := l.newBytesConnLocked(key, host, out, key.id|bytesReturnKey)
	c.held = holdEnd(program)
	seat.sendLocked(&SocketAccepted{Type: SocketAcceptedType, Lane: key.lane, From: key.peer, Key: FormatRoutingKey(key.id)}, nil, program)
	go l.pumpBytes(c, lane)
	return c
}

func (l *Lanes) closeBytes(c *bytesConn) {
	l.mu.Lock()
	l.closeBytesConnLocked(c)
	l.mu.Unlock()
}
