package storagehttp

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestReadExactKeepsTheReadErrorApartFromALengthMismatch(t *testing.T) {
	failure := errors.New("read deadline exceeded")
	for _, test := range []struct {
		name   string
		reader io.Reader
		want   error
	}{
		{"exact", bytes.NewReader([]byte("abcd")), nil},
		{"longer", bytes.NewReader([]byte("abcde")), ErrLengthMismatch},
		{"shorter", bytes.NewReader([]byte("abc")), io.ErrUnexpectedEOF},
		{"failed before the end", &failingReader{data: []byte("ab"), err: failure}, failure},
		{"failed after the payload", &failingReader{data: []byte("abcd"), err: failure}, failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload, err := ReadExact(test.reader, 4)
			if !errors.Is(err, test.want) {
				t.Fatalf("ReadExact error = %v, want %v", err, test.want)
			}
			if test.want == nil && string(payload) != "abcd" {
				t.Fatalf("ReadExact payload = %q, want abcd", payload)
			}
		})
	}
}
