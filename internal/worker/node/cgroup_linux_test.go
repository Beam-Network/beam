//go:build linux

package node

import (
	"os"
	"testing"
)

func TestProcParentReadsTheParent(t *testing.T) {
	if parent, err := procParent(os.Getpid()); err != nil || parent != os.Getppid() {
		t.Fatalf("procParent = %d, %v; want %d", parent, err, os.Getppid())
	}
}
