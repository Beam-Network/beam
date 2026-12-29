package seat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/modelserve"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestServeSeatRunnerGetsTheSeatScratchLimit(t *testing.T) {
	for _, test := range []struct {
		name    string
		scratch int64
		quota   scratchQuota
		want    int64
	}{
		{name: "no scratch_bytes", scratch: 0, want: 0},
		{name: "a 64 MiB slack", scratch: 1 << 30, want: 1<<30 + 64<<20},
		{name: "a 5 % slack", scratch: 100 << 30, want: 105 << 30},
		{name: "no slack", scratch: 3 << 20, quota: scratchQuota{noSlack: true}, want: 3 << 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := &seatHost{actions: &computehost.Handler{}, quota: test.quota, directory: t.TempDir(),
				spec: domain.Spec{Resources: domain.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20, ScratchBytes: test.scratch}},
				seat: runseat.Seat{SeatID: "seat_scratch", AttemptID: "att_scratch"}}
			serve := &seatServe{host: host}
			options := serve.managerOptions(t.TempDir(), "docker")
			if options.ContainerScratchLimit != test.want {
				t.Fatalf("ContainerScratchLimit = %d, want %d", options.ContainerScratchLimit, test.want)
			}
			if run := host.sandbox(runseat.SlotAction{Slot: "serve"}, t.TempDir(), 0).ScratchLimit; run != options.ContainerScratchLimit {
				t.Fatalf("a serve seat's limit %d, a run seat's %d", options.ContainerScratchLimit, run)
			}
		})
	}
}

func TestServeSeatContainerRunsWithTheSeatScratchBounds(t *testing.T) {
	for _, test := range []struct {
		name    string
		scratch int64
		want    string
	}{
		{name: "scratch_bytes", scratch: 1 << 30, want: "--ulimit=fsize=1140850688 --ulimit=core=0 --log-driver=none"},
		{name: "no scratch_bytes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newServeTestSeat(t, nil, false)
			f.host.spec.Resources.ScratchBytes = test.scratch
			engine, commands := engineLog(t, f.host.actions.Config.OCIBinary)
			f.host.actions.Config.OCIBinary = engine
			if failure := f.serve.start(context.Background()); failure != nil {
				t.Fatalf("seat start: %v", failure)
			}
			answer := f.serveOperation(t, f.serve, modelserve.OperationStart,
				map[string]any{"serviceId": "msvc_scratch00001", "predict": json.RawMessage(serveTestPredict)})
			if !strings.Contains(answer, `"type":"result"`) {
				t.Fatalf("serve.start answered %s", answer)
			}
			runs := 0
			for _, command := range commands() {
				if !strings.HasPrefix(command, "run ") {
					continue
				}
				runs++
				bounded := strings.Contains(command, "--ulimit") || strings.Contains(command, "--log-driver")
				if test.want != "" && !strings.Contains(command, test.want) || test.want == "" && bounded {
					t.Fatalf("the serving container's run %q, want the bounds %q", command, test.want)
				}
			}
			if runs != 1 {
				t.Fatalf("engine commands %v: %d runs", commands(), runs)
			}
		})
	}
}
