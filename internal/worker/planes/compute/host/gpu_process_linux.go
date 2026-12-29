//go:build linux

package host

import (
	"os/exec"
	"syscall"
)

func tieGPUContainerCLI(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
