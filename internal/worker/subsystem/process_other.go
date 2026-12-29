//go:build !linux

package subsystem

import "os/exec"

func dieWithParent(*exec.Cmd) {}
