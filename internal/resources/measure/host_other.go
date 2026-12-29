//go:build !linux

package measure

import (
	"context"
	"errors"
)

func Supported() bool { return false }

func detectHost(context.Context, string) (*Host, error) {
	return nil, errors.New("capacity detection needs Linux")
}

func probeGPUs(context.Context, string) *GPUProbe { return nil }

func ReleaseHost() {}

func LockHost() (bool, string, error) { return false, "", errors.New("capacity detection needs Linux") }

func filesystemSpace(string) (int64, int64, error) {
	return 0, 0, errors.New("filesystem space needs Linux")
}
