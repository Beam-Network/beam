//go:build unix

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHelperPlaneGroupLeader(t *testing.T) {
	if os.Getenv("BEAM_TEST_PLANE_GROUP") != "1" {
		return
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		os.Exit(3)
	}
	_ = os.WriteFile(filepath.Join(os.Getenv("BEAM_TEST_PLANE_DIR"), "child"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)

	signal.Ignore(syscall.SIGTERM)
	signalPlaneGroup()
	os.Exit(0)
}

func TestAPlaneWhoseNodeIsGoneStopsItsChildren(t *testing.T) {
	dir := t.TempDir()
	helper := exec.Command(os.Args[0], "-test.run=^TestHelperPlaneGroupLeader$")
	helper.Env = append(os.Environ(), "BEAM_TEST_PLANE_GROUP=1", "BEAM_TEST_PLANE_DIR="+dir)
	helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if output, err := helper.CombinedOutput(); err != nil {
		t.Fatalf("helper: %v: %s", err, output)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "child"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the plane's child outlived it")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if syscall.Getpgrp() == os.Getpid() {
		t.Skip("the test binary leads its group")
	}
	signalPlaneGroup()
}
