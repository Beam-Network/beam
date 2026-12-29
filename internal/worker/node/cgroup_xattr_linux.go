//go:build linux

package node

import (
	"errors"
	"strings"

	"golang.org/x/sys/unix"
)

func delegatedByXattr(dir string) (bool, error) {
	for _, attribute := range []string{"trusted.delegate", "user.delegate"} {
		value := make([]byte, 16)
		size, err := unix.Getxattr(dir, attribute, value)
		if err == nil && strings.TrimSpace(string(value[:size])) == "1" {
			return true, nil
		}
		if err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.ENOTSUP) {
			return false, err
		}
	}
	return false, nil
}
