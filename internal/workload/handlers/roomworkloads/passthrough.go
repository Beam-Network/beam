package roomworkloads

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

const sniPeekTimeout = 10 * time.Second

const maxClientHello = 16 << 10

type PassthroughHandler func(conn net.Conn, peeked []byte)

func peekServerName(conn net.Conn) (string, []byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(sniPeekTimeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	header := make([]byte, 5)
	if _, err := io.ReadFull(conn, header); err != nil {
		return "", header, err
	}
	length := int(binary.BigEndian.Uint16(header[3:5]))
	if header[0] != 0x16 || length == 0 || length > maxClientHello {
		return "", header, nil
	}
	body := make([]byte, length)
	n, err := io.ReadFull(conn, body)
	peeked := append(header, body[:n]...)
	if err != nil {
		return "", peeked, err
	}
	return clientHelloServerName(body), peeked, nil
}

func clientHelloServerName(message []byte) string {
	read := func(data []byte, size int) ([]byte, []byte, bool) {
		if len(data) < size {
			return nil, nil, false
		}
		return data[:size], data[size:], true
	}
	vector := func(data []byte, lengthBytes int) ([]byte, []byte, bool) {
		raw, rest, ok := read(data, lengthBytes)
		if !ok {
			return nil, nil, false
		}
		size := 0
		for _, b := range raw {
			size = size<<8 | int(b)
		}
		return read(rest, size)
	}
	if len(message) < 4 || message[0] != 1 {
		return ""
	}
	body, _, ok := read(message[4:], int(message[1])<<16|int(message[2])<<8|int(message[3]))
	if !ok {
		return ""
	}
	rest := body
	if _, rest, ok = read(rest, 2+32); !ok {
		return ""
	}
	if _, rest, ok = vector(rest, 1); !ok {
		return ""
	}
	if _, rest, ok = vector(rest, 2); !ok {
		return ""
	}
	if _, rest, ok = vector(rest, 1); !ok {
		return ""
	}
	extensions, _, ok := vector(rest, 2)
	if !ok {
		return ""
	}
	for len(extensions) >= 4 {
		kind := binary.BigEndian.Uint16(extensions[:2])
		var data []byte
		if data, extensions, ok = vector(extensions[2:], 2); !ok {
			return ""
		}
		if kind != 0 {
			continue
		}
		names, _, ok := vector(data, 2)
		for ok && len(names) >= 3 {
			nameType := names[0]
			var name []byte
			if name, names, ok = vector(names[1:], 2); ok && nameType == 0 {
				return strings.ToLower(string(name))
			}
		}
		return ""
	}
	return ""
}

type replayConn struct {
	net.Conn
	reader io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

type passthroughListener struct {
	raw    net.Listener
	route  func(serverName string) PassthroughHandler
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPassthroughListener(raw net.Listener, route func(string) PassthroughHandler) *passthroughListener {
	listener := &passthroughListener{raw: raw, route: route, conns: make(chan net.Conn), closed: make(chan struct{})}
	go listener.serve()
	return listener
}

func (l *passthroughListener) serve() {
	var wait time.Duration
	for {
		conn, err := l.raw.Accept()
		if err != nil {

			var temporary interface{ Temporary() bool }
			if !errors.Is(err, net.ErrClosed) && errors.As(err, &temporary) && temporary.Temporary() {
				wait = min(max(2*wait, 5*time.Millisecond), time.Second)
				select {
				case <-time.After(wait):
					continue
				case <-l.closed:
					return
				}
			}
			l.once.Do(func() { close(l.closed) })
			return
		}
		wait = 0
		go func() {
			name, peeked, err := peekServerName(conn)
			if err != nil {
				_ = conn.Close()
				return
			}
			if handler := l.route(name); name != "" && handler != nil {
				handler(conn, peeked)
				return
			}
			select {
			case l.conns <- &replayConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(peeked), conn)}:
			case <-l.closed:
				_ = conn.Close()
			}
		}()
	}
}

func (l *passthroughListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *passthroughListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.raw.Close()
}

func (l *passthroughListener) Addr() net.Addr { return l.raw.Addr() }

type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return relayedAddr{} }

func (l *chanListener) feed(conn net.Conn) error {
	select {
	case l.conns <- conn:
		return nil
	case <-l.closed:
		_ = conn.Close()
		return errors.New("the relayed listener is closed")
	}
}

type relayedAddr struct{}

func (relayedAddr) Network() string { return "relay" }
func (relayedAddr) String() string  { return "relay" }
