//go:build unix

package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeEngine(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
dir='` + dir + `'
case "$1" in
ps)
	echo "$@" >> "$dir/ps"
	case "$*" in *"label=beam.worker.workload=wl_seat"*"label=beam.worker.attempt=att_seat"*) printf 'c1\nc2\n' ;; esac
	;;
rm) shift 2; echo "$@" >> "$dir/removed" ;;
esac
`
	binary := filepath.Join(dir, "docker")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, dir
}

func TestRemoveWorkloadContainers(t *testing.T) {
	binary, dir := fakeEngine(t)
	handler, err := NewHandler(Config{ScratchRoot: t.TempDir(), OCIBinary: binary}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.RemoveWorkloadContainers(context.Background(), "wl_seat", "att_seat"); err != nil {
		t.Fatal(err)
	}
	if removed, _ := os.ReadFile(filepath.Join(dir, "removed")); strings.TrimSpace(string(removed)) != "c1 c2" {
		t.Fatalf("removed %q, want the seat's containers", removed)
	}
	if err := handler.RemoveWorkloadContainers(context.Background(), "wl_other", "att_other"); err != nil {
		t.Fatal(err)
	}
	if removed, _ := os.ReadFile(filepath.Join(dir, "removed")); strings.Count(string(removed), "\n") != 1 {
		t.Fatalf("removed %q: another attempt's containers are not the seat's", removed)
	}

	if err := handler.RemoveWorkloadContainers(context.Background(), "", "att_seat"); err != nil {
		t.Fatal(err)
	}
	if listed, _ := os.ReadFile(filepath.Join(dir, "ps")); strings.Count(string(listed), "\n") != 2 {
		t.Fatalf("listed %q", listed)
	}
}
