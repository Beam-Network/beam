//go:build linux

package node

import (
	"os/exec"
	"syscall"
)

func bornInCgroup(command *exec.Cmd, dir string) (release func(), ok bool) {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.UseCgroupFD, command.SysProcAttr.CgroupFD = true, fd
	return func() { _ = syscall.Close(fd) }, true
}
