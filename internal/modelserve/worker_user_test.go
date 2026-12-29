package modelserve

import (
	"os"
	"reflect"
	"testing"
)

func workerContainerUser() *ContainerUser {
	return &ContainerUser{UID: 65532, GID: 65532}
}

func TestWorkerServeContainerArgsAreUnchanged(t *testing.T) {
	user := workerContainerUser()
	if got := user.usernsArgs(); got != nil {
		t.Fatalf("usernsArgs() = %q, want none", got)
	}
	spec := containerSpec{name: "beam-serve-x", program: "/state/program", work: "/state/work",
		model: mount{source: "/models/m", target: "/workspace/model"}, memoryMiB: 2048, cpus: 2,
		labels: map[string]string{"beam.serve.agent": "seat"}, env: map[string]string{"BEAM": "1"},
		runtime: ContainerRuntime{Image: "ghcr.io/example-org/predict@sha256:abc", Command: []string{"python3", "/action/main.py"}},
		user:    user.arg(), userns: user.usernsArgs()}
	want := []string{"run", "--rm", "--interactive", "--pull=never", "--name=beam-serve-x",
		"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=512",
		"--memory=2048m", "--memory-swap=2048m", "--cpus=2.00", "--user=65532:65532",
		"--tmpfs=/tmp:rw,nosuid,nodev,size=256m",
		"--mount=type=bind,src=/state/program,dst=/action,readonly",
		"--mount=type=bind,src=/state/work,dst=/workspace",
		"--mount=type=bind,src=/models/m,dst=/workspace/model,readonly",
		"--label=beam.serve.agent=seat", "--workdir=/workspace", "--env=BEAM=1",
		"ghcr.io/example-org/predict@sha256:abc", "python3", "/action/main.py"}
	if got := containerArgs(spec); !reflect.DeepEqual(got, want) {
		t.Fatalf("containerArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestWorkerContainerUserAppliesAsRootOnly(t *testing.T) {
	effective := workerContainerUser().effective()
	if os.Geteuid() != 0 {
		if effective != nil {
			t.Fatalf("effective() = %+v for a Worker not run as root, want none", effective)
		}
		return
	}
	if effective == nil || effective.Owner != nil || effective.usernsArgs() != nil {
		t.Fatalf("effective() = %+v, want 65532:65532 with no owner and no map", effective)
	}
	if uid, gid := effective.fileOwner(); uid != 65532 || gid != 65532 {
		t.Fatalf("fileOwner() = %d:%d, want 65532:65532", uid, gid)
	}
}
