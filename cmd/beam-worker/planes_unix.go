//go:build unix

package main

import (
	"os"
	"syscall"
)

func signalPlaneGroup() {
	if pid := os.Getpid(); syscall.Getpgrp() == pid {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}
