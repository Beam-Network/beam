//go:build linux

package host

import (
	"context"
	"syscall"
	"testing"
)

func TestGPUContainerCLIIsTiedToItsProcess(t *testing.T) {
	runner := newStrongSandboxRunner("/bin/echo", "", 0, nil).(*strongSandboxRunner)
	command, _, err := runner.ociCommand(context.Background(), SandboxExecution{Sandbox: gpuTestSandbox(),
		ActionRoot: t.TempDir(), Workspace: t.TempDir(), GPUDevices: []string{"0"}, GPULockDirectory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if attributes := command.SysProcAttr; attributes == nil || !attributes.Setpgid || attributes.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("GPU docker run process attributes %+v, want its own group and SIGKILL when its parent dies", attributes)
	}
}
