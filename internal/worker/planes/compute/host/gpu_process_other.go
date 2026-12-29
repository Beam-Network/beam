//go:build !linux

package host

import "os/exec"

func tieGPUContainerCLI(*exec.Cmd) {}
