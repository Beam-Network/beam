package wcp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

type recordingReader struct {
	data    []byte
	largest int
}

func (r *recordingReader) Read(p []byte) (int, error) {
	if len(p) > r.largest {
		r.largest = len(p)
	}
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestFramedReadShortBodyAllocatesOnlyReceivedBytes(t *testing.T) {
	frame := make([]byte, 4, 4+16)
	binary.BigEndian.PutUint32(frame, maxFrameBytes)
	frame = append(frame, bytes.Repeat([]byte{'x'}, 16)...)
	reader := &recordingReader{data: frame}
	if _, err := (&framedConn{reader: reader}).read(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if reader.largest >= 64<<10 {
		t.Fatalf("read handed the connection a %d byte buffer for a 16 byte body", reader.largest)
	}
}

func TestFramedReadRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	sent, err := newFramedConn(&wire).write(TypeHello, "", map[string]string{"worker_id": "worker-1"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	received, err := newFramedConn(&wire).read()
	if err != nil {
		t.Fatal(err)
	}
	if received.MessageID != sent.MessageID || received.Type != TypeHello || received.Sequence != sent.Sequence {
		t.Fatalf("received envelope %+v, want %+v", received, sent)
	}
	payload, err := decodePayload[map[string]string](received)
	if err != nil {
		t.Fatal(err)
	}
	if payload["worker_id"] != "worker-1" {
		t.Fatalf("payload = %v", payload)
	}
}
