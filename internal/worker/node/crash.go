package node

import (
	"io"
	"os"
	"sync"
	"time"
)

const crashTail = 256 << 10

type stderrTail struct {
	mu     sync.Mutex
	tail   []byte
	copied chan struct{}

	last time.Time
}

func startStderrTail(out io.Writer) (*stderrTail, *os.File, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	tail := &stderrTail{copied: make(chan struct{}), last: time.Now()}
	go func() {
		defer close(tail.copied)
		defer reader.Close()
		buffer := make([]byte, 32<<10)
		for {
			count, err := reader.Read(buffer)
			if count > 0 {
				_, _ = out.Write(buffer[:count])
				tail.mu.Lock()
				tail.tail = append(tail.tail, buffer[:count]...)
				if len(tail.tail) > crashTail {
					tail.tail = append([]byte(nil), tail.tail[len(tail.tail)-crashTail:]...)
				}
				tail.last = time.Now()
				tail.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return tail, writer, nil
}

func (t *stderrTail) settled() []byte {
	exited := time.Now()
	select {
	case <-t.copied:
	case <-time.After(settleClose):
		for time.Since(exited) < settleMaximum {
			t.mu.Lock()
			last := t.last
			t.mu.Unlock()
			if last.Before(exited) {
				last = exited
			}
			if time.Since(last) >= settleQuiet {
				break
			}
			select {
			case <-t.copied:
			case <-time.After(20 * time.Millisecond):
				continue
			}
			break
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.tail...)
}

const (
	settleClose   = 500 * time.Millisecond
	settleQuiet   = 200 * time.Millisecond
	settleMaximum = 2 * time.Second
)
