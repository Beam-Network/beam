//go:build unix

package host

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
)

func TestOCICommandPidsLimitFollowsTheHeldGPUs(t *testing.T) {
	execution := SandboxExecution{
		Sandbox: contracts.ActionSandbox{Runtime: SandboxOCI,
			OCIImage: "registry.example/train@sha256:" + strings.Repeat("a", 64), Command: []string{"torchrun"}},
		Entrypoint: filepath.Join(t.TempDir(), "artifact"), Workspace: t.TempDir(), MemoryLimitMB: 16384,
		GPULockDirectory: t.TempDir(),
	}
	sevenGPUs := []string{"0", "1", "2", "3", "4", "5", "6"}
	for _, tc := range []struct {
		name    string
		maxPids int64
		gpus    []string
		want    string
	}{
		{"no GPU", 0, nil, "--pids-limit=64"},
		{"no GPU under a maximum", 4096, nil, "--pids-limit=64"},
		{"one GPU", 0, []string{"3"}, "--pids-limit=576"},
		{"seven GPUs", 0, sevenGPUs, "--pids-limit=3648"},
		{"seven GPUs over the operator's maximum", 2048, sevenGPUs, "--pids-limit=2048"},
		{"sixteen GPUs over the default maximum", 0, []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}, "--pids-limit=8192"},
		{"a maximum under the base", 16, sevenGPUs, "--pids-limit=64"},
	} {

		runner := newStrongSandboxRunner("/bin/echo", "/bin/echo", tc.maxPids, nil).(*strongSandboxRunner)
		execution.GPUDevices = tc.gpus
		command, _, err := runner.ociCommand(context.Background(), execution)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		limits := slices.DeleteFunc(slices.Clone(command.Args), func(arg string) bool { return !strings.HasPrefix(arg, "--pids-limit=") })
		if len(limits) != 1 || limits[0] != tc.want {
			t.Errorf("%s: pids limits %v, want %s", tc.name, limits, tc.want)
		}
	}
}

func TestParseSandboxMaxPids(t *testing.T) {
	for value, want := range map[string]int64{
		"":      DefaultSandboxMaxPids,
		"16384": 16384,
		" 600 ": 600,
		"32":    SandboxBasePids,
		"0":     DefaultSandboxMaxPids,
		"-5":    DefaultSandboxMaxPids,
		"lots":  DefaultSandboxMaxPids,
	} {
		logged := false
		got := ParseSandboxMaxPids("--action-max-pids", value, func(string, ...any) { logged = true })
		if got != want {
			t.Errorf("%q: %d, want %d", value, got, want)
		}
		if wantLog := value != "" && got != 16384 && got != 600; logged != wantLog {
			t.Errorf("%q: logged %v, want %v", value, logged, wantLog)
		}
	}
}
