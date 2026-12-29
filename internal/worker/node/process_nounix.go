//go:build !unix

package node

import "os/exec"

func ownProcessGroup(*exec.Cmd) {}

func killGroup(int) {}
