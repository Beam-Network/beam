//go:build !linux

package node

import "os/exec"

func dieWithParent(*exec.Cmd) {}
