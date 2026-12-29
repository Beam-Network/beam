//go:build unix

package gpulock

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestSharedAndExclusiveLocksNeverHoldOneDevice(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gpu-locks")
	first, err := Shared(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Shared(dir, 0)
	if err != nil {
		t.Fatalf("a second transcoder session on GPU 0: %v", err)
	}
	devices, release, err := Exclusive(dir, 1, 2)
	if err != nil || !slices.Equal(devices, []string{"1"}) {
		t.Fatalf("a seat beside two transcoder sessions on GPU 0 got %v, %v; want GPU 1", devices, err)
	}
	if _, _, err := Exclusive(dir, 1, 2); !errors.As(err, new(*BusyError)) {
		t.Fatalf("a second seat: %v, want busy (GPU 0 encodes, GPU 1 is a seat's)", err)
	}
	if _, err := Shared(dir, 1); !errors.As(err, new(*HeldError)) {
		t.Fatalf("a transcoder session on the seat's GPU 1: %v, want held", err)
	}
	first.Release()
	if _, _, err := Exclusive(dir, 1, 1); err == nil {
		t.Fatal("a seat took GPU 0 while one transcoder session still encodes on it")
	}
	second.Release()
	second.Release()
	devices, releaseZero, err := Exclusive(dir, 1, 1)
	if err != nil || !slices.Equal(devices, []string{"0"}) {
		t.Fatalf("a seat once the transcoder sessions ended got %v, %v", devices, err)
	}
	releaseZero()
	release()
}

func TestLocksHoldAcrossProcesses(t *testing.T) {
	if os.Getenv("GPULOCK_HOLD_DIR") != "" {
		return
	}
	dir := filepath.Join(t.TempDir(), "gpu-locks")
	holder := exec.Command(os.Args[0], "-test.run=^TestHelperHoldShared$")
	holder.Env = append(os.Environ(), "GPULOCK_HOLD_DIR="+dir, "GPULOCK_HOLD_DEVICE=0")
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Process.Kill(); _ = holder.Wait() }()
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err == nil && line != "locked\n" {
			err = errors.New("holder said " + strconv.Quote(line))
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the transcoder process did not lock its GPU")
	}
	if _, _, err := Exclusive(dir, 1, 1); !errors.As(err, new(*BusyError)) {
		t.Fatalf("a seat in another process took the GPU a transcoder process encodes on: %v", err)
	}
	_ = holder.Process.Kill()
	_ = holder.Wait()
	devices, release, err := Exclusive(dir, 1, 1)
	if err != nil || !slices.Equal(devices, []string{"0"}) {
		t.Fatalf("a seat after the transcoder process died got %v, %v", devices, err)
	}
	release()
}

func TestHelperHoldShared(t *testing.T) {
	dir := os.Getenv("GPULOCK_HOLD_DIR")
	if dir == "" {
		t.Skip("helper process")
	}
	device, _ := strconv.Atoi(os.Getenv("GPULOCK_HOLD_DEVICE"))
	if _, err := Shared(dir, device); err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stdout.WriteString("locked\n")
	time.Sleep(time.Minute)
}

func TestParseDevices(t *testing.T) {
	devices, err := ParseDevices(" 3,1 ,2")
	if err != nil || !slices.Equal(devices, []int{1, 2, 3}) {
		t.Fatalf("ParseDevices: %v, %v", devices, err)
	}
	for _, bad := range []string{"1,1", "-1", "64", "x"} {
		if _, err := ParseDevices(bad); err == nil {
			t.Fatalf("ParseDevices(%q) accepted", bad)
		}
	}
	if both := Overlap([]int{1, 3}, Range(2)); !slices.Equal(both, []int{1}) {
		t.Fatalf("Overlap: %v", both)
	}
	if text := FormatDevices([]int{0, 2}); text != "0,2" {
		t.Fatalf("FormatDevices: %q", text)
	}
}

func TestSharedLockFileHeldByAChild(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gpu-locks")
	lock, err := Shared(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("/bin/sh", "-c", "exec sleep 30")
	child.ExtraFiles = []*os.File{lock.File()}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	lock.Release()
	if lock.File() != nil {
		t.Fatal("a released lock still has its file")
	}
	if _, _, err := Exclusive(dir, 1, 1); err == nil {
		t.Fatal("a seat took the GPU the child still holds")
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	_, release, err := Exclusive(dir, 1, 1)
	if err != nil {
		t.Fatalf("a seat once the child ended: %v", err)
	}
	release()
}

func TestVisibleDevicesWarning(t *testing.T) {
	for value, warn := range map[string]bool{"": false, "all": false, "void": false, "none": false, "0,1": true, "GPU-1234": true} {
		t.Setenv("NVIDIA_VISIBLE_DEVICES", value)
		if got := VisibleDevicesWarning() != ""; got != warn {
			t.Fatalf("NVIDIA_VISIBLE_DEVICES=%q warns %v", value, got)
		}
	}
}
