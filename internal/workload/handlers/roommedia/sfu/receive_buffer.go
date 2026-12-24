package sfu

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/pion/transport/v4/packetio"
)

const (
	maxReceiveAge      = time.Second
	receiveBufferBytes = 1_000_000
	rtcpBufferBytes    = 100_000
	arrivalBytes       = 8
)

func receiveBuffers(packetType packetio.BufferPacketType, _ uint32) io.ReadWriteCloser {
	buffer := packetio.NewBuffer()
	if packetType != packetio.RTPBufferPacket {
		buffer.SetLimitSize(rtcpBufferBytes)
		return buffer
	}
	buffer.SetLimitSize(receiveBufferBytes)
	return &freshBuffer{buffer: buffer, maxAge: maxReceiveAge, now: time.Now}
}

type freshBuffer struct {
	buffer *packetio.Buffer
	maxAge time.Duration
	now    func() time.Time

	writeMu sync.Mutex
	in      []byte
	readMu  sync.Mutex
	out     []byte
}

func (b *freshBuffer) Write(packet []byte) (int, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.in = binary.BigEndian.AppendUint64(b.in[:0], uint64(b.now().UnixNano()))
	b.in = append(b.in, packet...)
	if _, err := b.buffer.Write(b.in); err != nil {
		return 0, err
	}
	return len(packet), nil
}

func (b *freshBuffer) Read(packet []byte) (int, error) {
	b.readMu.Lock()
	defer b.readMu.Unlock()
	if need := len(packet) + arrivalBytes; cap(b.out) < need {
		b.out = make([]byte, need)
	}
	out := b.out[:len(packet)+arrivalBytes]
	for {
		n, err := b.buffer.Read(out)
		if errors.Is(err, io.ErrShortBuffer) {
			return copy(packet, out[arrivalBytes:n]), err
		}
		if err != nil {
			return 0, err
		}
		if n < arrivalBytes {
			continue
		}
		arrived := time.Unix(0, int64(binary.BigEndian.Uint64(out)))
		if b.now().Sub(arrived) > b.maxAge {
			continue
		}
		return copy(packet, out[arrivalBytes:n]), nil
	}
}

func (b *freshBuffer) Close() error { return b.buffer.Close() }

func (b *freshBuffer) SetReadDeadline(t time.Time) error { return b.buffer.SetReadDeadline(t) }
