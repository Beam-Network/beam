package planeapi

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const WriteTimeout = 15 * time.Second

var writeTimeout = WriteTimeout

type Conn struct {
	conn    net.Conn
	scanner *bufio.Scanner

	mu        sync.Mutex
	queue     []*outgoing
	failure   error
	wake      chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

type outgoing struct {
	data  []byte
	state atomic.Int32
	done  chan error
}

const (
	frameQueued int32 = iota
	frameWriting
	frameAbandoned
)

func NewConn(conn net.Conn) *Conn {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64<<10), MaxFrameBytes)
	c := &Conn{conn: conn, scanner: scanner, wake: make(chan struct{}, 1), closed: make(chan struct{})}
	go c.write()
	return c
}

func (c *Conn) Send(frame Frame) error { return c.SendBy(time.Time{}, frame) }

func (c *Conn) SendBy(deadline time.Time, frame Frame) error {
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	item, err := c.enqueue(frame)
	if err != nil {
		return err
	}
	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case err := <-item.done:
		return err
	case <-expired:

		item.state.CompareAndSwap(frameQueued, frameAbandoned)
		return os.ErrDeadlineExceeded
	}
}

func (c *Conn) Post(frame Frame) error {
	_, err := c.enqueue(frame)
	return err
}

func (c *Conn) enqueue(frame Frame) (*outgoing, error) {
	data, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	item := &outgoing{data: append(data, '\n'), done: make(chan error, 1)}
	c.mu.Lock()
	if c.failure != nil {
		failure := c.failure
		c.mu.Unlock()
		return nil, failure
	}
	c.queue = append(c.queue, item)
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return item, nil
}

func (c *Conn) write() {
	for {
		c.mu.Lock()
		if c.failure != nil {
			c.mu.Unlock()
			return
		}
		if len(c.queue) == 0 {
			c.mu.Unlock()
			select {
			case <-c.wake:
			case <-c.closed:
			}
			continue
		}
		item := c.queue[0]
		c.queue = c.queue[1:]
		c.mu.Unlock()
		if !item.state.CompareAndSwap(frameQueued, frameWriting) {
			continue
		}
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		_, err := c.conn.Write(item.data)
		if err != nil {
			err = fmt.Errorf("%w: write: %v", ErrPlaneGone, err)
			item.done <- err
			c.fail(err)
			return
		}
		item.done <- nil
	}
}

func (c *Conn) fail(err error) {
	c.mu.Lock()
	if c.failure == nil {
		c.failure = err
	}
	queue := c.queue
	c.queue = nil
	c.mu.Unlock()
	for _, item := range queue {
		item.done <- err
	}
	c.closeOnce.Do(func() { close(c.closed) })
	_ = c.conn.Close()
}

func (c *Conn) Receive() (Frame, error) {
	if !c.scanner.Scan() {
		if err := c.scanner.Err(); err != nil {
			return Frame{}, err
		}
		return Frame{}, ErrPlaneGone
	}
	var frame Frame
	if err := json.Unmarshal(c.scanner.Bytes(), &frame); err != nil {
		return Frame{}, fmt.Errorf("decode plane frame: %w", err)
	}
	if frame.Type == "" {
		return Frame{}, errors.New("plane frame without a type")
	}
	return frame, nil
}

func (c *Conn) Close() error {
	c.fail(fmt.Errorf("%w: connection closed", ErrPlaneGone))
	return nil
}

const maxSocketPath = 100

const helloTimeout = 10 * time.Second

type Listener struct {
	listener *net.UnixListener
	plane    string
	path     string
	secret   string

	temporary string
	closeOnce sync.Once
}

func Listen(dir, plane string) (*Listener, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, plane+".sock")
	temporary := ""
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if len(path) > maxSocketPath {
		created, err := os.MkdirTemp("", "beam-plane-")
		if err != nil {
			return nil, err
		}
		temporary, path = created, filepath.Join(created, plane+".sock")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		if temporary != "" {
			_ = os.RemoveAll(temporary)
		}
		return nil, err
	}
	listener.SetUnlinkOnClose(true)
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return &Listener{listener: listener, plane: plane, path: path, secret: hex.EncodeToString(secret), temporary: temporary}, nil
}

func (l *Listener) Path() string { return l.path }

func (l *Listener) Secret() string { return l.secret }

func (l *Listener) Environment() []string {
	return []string{SocketEnvironment + "=" + l.path, SecretEnvironment + "=" + l.secret}
}

func (l *Listener) Accept(ctx context.Context) (*Conn, Hello, error) {
	stop := context.AfterFunc(ctx, func() { _ = l.listener.Close() })
	defer stop()
	for {
		raw, err := l.listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil, Hello{}, ctx.Err()
			}
			return nil, Hello{}, err
		}
		_ = raw.SetReadDeadline(time.Now().Add(helloTimeout))
		conn := NewConn(raw)
		frame, err := conn.Receive()
		if err == nil && frame.Type == FrameHello && frame.Hello != nil && frame.Hello.Plane == l.plane &&
			subtle.ConstantTimeCompare([]byte(frame.Hello.Secret), []byte(l.secret)) == 1 {
			_ = raw.SetReadDeadline(time.Time{})
			return conn, *frame.Hello, nil
		}
		_ = conn.Close()
	}
}

func (l *Listener) Close() error {
	var err error
	l.closeOnce.Do(func() {
		err = l.listener.Close()
		if l.temporary != "" {
			_ = os.RemoveAll(l.temporary)
		}
	})
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func DialFromEnvironment(plane, version string) (*Conn, error) {
	path, secret := os.Getenv(SocketEnvironment), os.Getenv(SecretEnvironment)
	_ = os.Unsetenv(SocketEnvironment)
	_ = os.Unsetenv(SecretEnvironment)
	if path == "" || secret == "" {
		return nil, errors.New("the plane's socket and secret are missing: a plane is started by beam-worker serve")
	}
	return Dial(path, Hello{Plane: plane, Secret: secret, PID: os.Getpid(), Version: version})
}

func Dial(path string, hello Hello) (*Conn, error) {
	raw, err := net.DialTimeout("unix", path, helloTimeout)
	if err != nil {
		return nil, err
	}
	conn := NewConn(raw)
	if err := conn.Send(Frame{Type: FrameHello, Hello: &hello}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
