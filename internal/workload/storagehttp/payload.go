package storagehttp

import (
	"errors"
	"io"
)

var ErrLengthMismatch = errors.New("source payload exceeds admitted length")

func ReadExact(reader io.Reader, length int64) ([]byte, error) {
	if length <= 0 {
		return nil, errors.New("invalid source payload length")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, err
	}
	var extra [1]byte
	n, err := io.ReadFull(reader, extra[:])
	if n > 0 {
		return nil, ErrLengthMismatch
	}
	if err != io.EOF {
		return nil, err
	}
	return payload, nil
}
