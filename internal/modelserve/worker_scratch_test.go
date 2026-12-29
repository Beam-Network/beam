package modelserve

import (
	"reflect"
	"strings"
	"testing"
)

func TestWorkerServeContainerArgsCarryTheSeatScratchLimit(t *testing.T) {
	user := workerContainerUser()
	spec := containerSpec{name: "beam-serve-x", program: "/state/program", work: "/state/work",
		model: mount{source: "/models/m", target: "/workspace/model"}, memoryMiB: 2048, cpus: 2,
		runtime: ContainerRuntime{Image: "ghcr.io/example-org/predict@sha256:abc", Command: []string{"python3", "/action/main.py"}},
		user:    user.arg(), userns: user.usernsArgs(), scratchLimit: 1<<30 + 64<<20}
	bounds := []string{"--ulimit=fsize=1140850688", "--ulimit=core=0", "--log-driver=none"}
	head := []string{"run", "--rm", "--interactive", "--pull=never", "--name=beam-serve-x",
		"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=512",
		"--memory=2048m", "--memory-swap=2048m", "--cpus=2.00", "--user=65532:65532"}
	got := containerArgs(spec)
	if len(got) < len(head)+len(bounds) || !reflect.DeepEqual(got[:len(head)+len(bounds)], append(head, bounds...)) {
		t.Fatalf("containerArgs =\n%q\nwant it to start with\n%q", got, append(head, bounds...))
	}
	spec.scratchLimit = 0
	for _, arg := range containerArgs(spec) {
		if strings.HasPrefix(arg, "--ulimit") || strings.HasPrefix(arg, "--log-driver") {
			t.Fatalf("a container without a scratch limit has %s", arg)
		}
	}
}
