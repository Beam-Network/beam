//go:build unix

package modelserve

import "syscall"

const frameOpenNonBlock = syscall.O_NONBLOCK
