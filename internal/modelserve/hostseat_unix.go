//go:build unix

package modelserve

import "syscall"

const openNoFollowModelserve = syscall.O_NOFOLLOW
