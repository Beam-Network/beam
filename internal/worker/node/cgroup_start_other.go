//go:build !linux

package node

import "os/exec"

func bornInCgroup(*exec.Cmd, string) (func(), bool) { return nil, false }
