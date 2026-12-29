//go:build !unix

package modelserve

import "os/exec"

func ownProcessGroup(*exec.Cmd) {}

func killProcessGroup(int) {}

func killPID(int) {}

func killGroup(int) {}
