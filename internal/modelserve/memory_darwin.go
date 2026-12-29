//go:build darwin

package modelserve

import "golang.org/x/sys/unix"

func totalMemory() uint64 {
	value, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return value
}
