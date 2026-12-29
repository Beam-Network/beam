//go:build linux

package subsystem

import (
	"context"
	"syscall"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/domain"
	transferhandler "github.com/Beam-Network/beam/internal/workload/handlers/transfer"
)

func TestSubsystemChildrenDieWithTheirParent(t *testing.T) {
	handler, err := NewProcessHandler(transferhandler.NewHandler(nil), Config{})
	if err != nil {
		t.Fatal(err)
	}
	command, err := handler.command(context.Background(), domain.KindTransferMultipart, "e30")
	if err != nil {
		t.Fatal(err)
	}
	if command.SysProcAttr == nil || command.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("SysProcAttr = %+v, want Pdeathsig SIGKILL", command.SysProcAttr)
	}
}
