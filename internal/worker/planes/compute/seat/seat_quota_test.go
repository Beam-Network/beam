package seat

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func writeFilled(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScratchQuotaLimit(t *testing.T) {
	quota := scratchQuota{}
	if got := quota.limit(0); got != 0 {
		t.Fatalf("no reservation: limit %d, want none", got)
	}
	if got := quota.limit(1 << 30); got != 1<<30+scratchQuotaSlackBytes {
		t.Fatalf("1 GiB: limit %d, want the 64 MiB slack", got)
	}
	if got := quota.limit(100 << 30); got != 100<<30+5<<30 {
		t.Fatalf("100 GiB: limit %d, want a 5 %% slack", got)
	}
	if got := (scratchQuota{noSlack: true}).limit(1 << 20); got != 1<<20 {
		t.Fatalf("no slack: limit %d", got)
	}
}

func stageCopy(t *testing.T, host *seatHost, digest, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	var releases []func()
	if err := host.copyStagedInput(filepath.Join(host.artifacts, digest), target, &releases); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
	})
}

func measured(t *testing.T, host *seatHost, limit int64) *scratchMeasure {
	t.Helper()
	measure, ok := host.measureScratch(context.Background(), limit)
	if !ok {
		t.Fatal("no measure")
	}
	return measure
}

func quotaHost(t *testing.T) *seatHost {
	t.Helper()
	root := t.TempDir()
	host := &seatHost{directory: runseat.SeatDirectory(root, "att_quota"), workspace: runseat.WorkspaceDirectory(root, "att_quota"),
		done: make(chan struct{})}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := os.MkdirAll(host.artifacts, 0o700); err != nil {
		t.Fatal(err)
	}
	return host
}

func TestScratchUsageMeasuresTheSeatsWorkspaces(t *testing.T) {
	host := quotaHost(t)
	root := filepath.Dir(filepath.Dir(host.directory))
	const mib = 1 << 20
	writeFilled(t, filepath.Join(host.workspace, "data"), mib)
	if err := os.Link(filepath.Join(host.workspace, "data"), filepath.Join(host.workspace, "data-again")); err != nil {
		t.Fatal(err)
	}
	writeFilled(t, filepath.Join(host.directory, "invocation-1", "outputs", "out"), mib)
	digest := strings.Repeat("c", 64)
	writeFilled(t, filepath.Join(host.artifacts, digest), mib)
	stageCopy(t, host, digest, filepath.Join(host.directory, "invocation-1", "inputs", "data", digest))
	writeFilled(t, filepath.Join(host.directory, "models", "train", "base", "weights"), 8*mib)
	writeFilled(t, filepath.Join(root, "outside"), 8*mib)
	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(host.workspace, "link")); err != nil {
		t.Fatal(err)
	}
	sparse, err := os.Create(filepath.Join(host.workspace, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sparse.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	sparse.Close()
	hidden := filepath.Join(host.workspace, "hidden")
	writeFilled(t, filepath.Join(hidden, "file"), mib)
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o700) })

	measure := measured(t, host, 1<<40)
	if measure.err != nil || measure.unmeasured != "" {
		t.Fatalf("measure: %v %q", measure.err, measure.unmeasured)
	}

	if measure.used < 4*mib || measure.used > 4*mib+128<<10 {
		t.Fatalf("used %d bytes, want about 4 MiB", measure.used)
	}

	if bounded := measured(t, host, 0); bounded.used <= 0 || bounded.used > measure.used {
		t.Fatalf("bounded walk: %d", bounded.used)
	}
}

func TestScratchMeasureChargesEntriesAndBoundsTheWalk(t *testing.T) {
	host := quotaHost(t)
	for index := range 200 {
		if err := os.WriteFile(filepath.Join(host.workspace, "empty-"+strconv.Itoa(index)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if measure := measured(t, host, 1<<40); measure.used < 200*scratchQuotaEntryBytes || measure.unmeasured != "" {
		t.Fatalf("200 empty files: %d bytes, %q", measure.used, measure.unmeasured)
	}
	host.quota.maxEntries = 100
	measure := measured(t, host, 1<<40)
	if !measure.over() || !strings.Contains(measure.unmeasured, "more than 100 entries") {
		t.Fatalf("over the entry budget: %q", measure.unmeasured)
	}
	host.quota = scratchQuota{walkBudget: time.Nanosecond}
	for index := range 2 * scratchQuotaReadBatch {
		if err := os.WriteFile(filepath.Join(host.workspace, "more-"+strconv.Itoa(index)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if measure := measured(t, host, 1<<40); !strings.Contains(measure.unmeasured, "takes more than") {
		t.Fatalf("over the time budget: %q", measure.unmeasured)
	}
}

func TestScratchWalkNeverFollowsALink(t *testing.T) {
	host := quotaHost(t)
	outside := filepath.Join(t.TempDir(), "host")
	writeFilled(t, filepath.Join(outside, "big"), 4<<20)
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	if err := os.Symlink(outside, filepath.Join(host.workspace, "escape")); err != nil {
		t.Fatal(err)
	}
	if measure := measured(t, host, 1<<40); measure.used > 1<<20 || measure.unmeasured != "" {
		t.Fatalf("the link was followed: %d bytes, %q", measure.used, measure.unmeasured)
	}

	if err := os.Symlink(outside, filepath.Join(host.directory, "invocation-swapped")); err != nil {
		t.Fatal(err)
	}
	measure := scratchQuota{}.measure(1 << 40)
	walkScratch(filepath.Join(host.directory, "invocation-swapped"), measure, nil)
	if measure.used != 0 || measure.unmeasured == "" {
		t.Fatalf("a root swapped for a link: %d bytes, %q", measure.used, measure.unmeasured)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("the folder behind the link changed: %v %v", info.Mode(), err)
	}
}

type fillRunner struct {
	size int

	mu      sync.Mutex
	removed []string
}

func (r *fillRunner) Execute(ctx context.Context, execution computehost.SandboxExecution) (computehost.SandboxResult, error) {
	if err := os.WriteFile(filepath.Join(execution.Workspace, "outputs", "fill"), bytes.Repeat([]byte{'x'}, r.size), 0o600); err != nil {
		return computehost.SandboxResult{}, err
	}
	<-ctx.Done()
	return computehost.SandboxResult{}, errors.New("action sandbox terminated")
}

func (r *fillRunner) RemoveWorkloadContainers(_ context.Context, workloadID, attemptID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, workloadID+"/"+attemptID)
	return nil
}

func TestTaskSeatOverItsScratchQuotaLeavesFailed(t *testing.T) {
	root := t.TempDir()
	runner := &fillRunner{size: 2 << 20}
	slot := runseat.SlotAction{Slot: "train", Package: "@beam/train", Version: "1.0.0",
		Sandbox: contracts.ActionSandbox{Runtime: computehost.SandboxOCI, OCIImage: "registry.example/train@sha256:" + strings.Repeat("b", 64)}}
	host := &seatHost{
		actions: &computehost.Handler{Config: computehost.Config{ScratchRoot: root, MaximumTimeout: time.Minute}, Runner: runner},
		spec: domain.Spec{WorkloadID: "wl_quota", AttemptID: "att_quota", Kind: domain.KindRunSeat,
			Resources: domain.Resources{CPUMillis: 1000, MemoryBytes: 256 << 20, ScratchBytes: 1 << 20}},
		seat:      runseat.Seat{RunID: "drun_quota", SeatID: "seat_quota", AttemptID: "att_quota", Lifetime: "task", Slots: []runseat.SlotAction{slot}},
		directory: runseat.SeatDirectory(root, "att_quota"), workspace: runseat.WorkspaceDirectory(root, "att_quota"),
		inbox: runseat.InboxDirectory(root, "att_quota"), done: make(chan struct{}),
		quota: scratchQuota{interval: 10 * time.Millisecond, noSlack: true},
	}
	host.artifacts = filepath.Join(host.workspace, "artifacts")
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	host.entrypoints = map[string]string{}
	tasks := &seatTasks{host: host}
	host.lifetime = tasks
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if failure := tasks.start(ctx); failure != nil {
		t.Fatal(failure)
	}
	go host.watchScratch(ctx)
	tasks.handle(ctx, runseat.Message{Type: runseat.MessageTaskInvoke, TaskInvoke: &runcontrol.TaskInvoke{
		StepRef: runcontrol.StepRef{Phase: "round", Round: 1, StepID: "train"}, InvocationID: "inv_quota", Slot: "train"}})

	select {
	case <-host.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the seat over its scratch quota did not end")
	}
	var failure *seatFailure
	if !errors.As(host.endErr, &failure) || failure.code != "sandbox_failed" || failure.retryable ||
		!strings.HasPrefix(failure.detail, scratchQuotaReason+":") {
		t.Fatalf("the seat ended with %v, want sandbox_failed %s", host.endErr, scratchQuotaReason)
	}
	var result *runseat.TaskResult
	var left *runseat.Left
	for _, event := range host.state.Events {
		switch event.Kind {
		case runseat.EventTaskResult:
			result = event.TaskResult
		case runseat.EventLeft:
			if left != nil {
				t.Fatal("the seat left twice")
			}
			left = event.Left
		}
	}
	if result == nil || result.Failure == nil || result.Failure.Code != "sandbox_failed" || result.Failure.Retryable ||
		result.Failure.Detail == nil || !strings.HasPrefix(*result.Failure.Detail, scratchQuotaReason) {
		t.Fatalf("task result %+v, want the quota failure", result)
	}
	if left == nil || left.Reason != "failed" || left.Failure == nil || left.Failure.Code != "sandbox_failed" ||
		left.Failure.Detail == nil || !strings.HasPrefix(*left.Failure.Detail, scratchQuotaReason) {
		t.Fatalf("left %+v, want failed with the quota reason", left)
	}
	runner.mu.Lock()
	removed := append([]string(nil), runner.removed...)
	runner.mu.Unlock()
	if len(removed) != 1 || removed[0] != "wl_quota/att_quota" {
		t.Fatalf("containers removed %v, want the seat's attempt", removed)
	}

	if roots := host.scratchRoots(); len(roots) != 1 {
		t.Fatalf("scratch roots left: %v", roots)
	}
}

func TestSessionSeatOverItsScratchQuotaLeavesFailed(t *testing.T) {
	session := partsSession(t, newWorkerExchange())
	host := session.host
	stopped := false
	session.cancel = func() { stopped = true }
	host.lifetime = session
	host.spec.Resources.ScratchBytes = 1 << 20
	host.quota = scratchQuota{interval: 10 * time.Millisecond, noSlack: true}
	writeFilled(t, filepath.Join(host.workspace, "state", "big"), 2<<20)
	host.watchScratch(context.Background())

	session.mu.Lock()
	failed, cause := session.failed, session.failure
	session.mu.Unlock()
	if !failed || !stopped || cause == nil || !strings.HasPrefix(cause.detail, scratchQuotaReason) {
		t.Fatalf("failed %v, stopped %v, cause %v", failed, stopped, cause)
	}

	session.fail(context.Background(), failf("sandbox_failed", false, "again"))
	lefts := 0
	for _, event := range host.state.Events {
		if event.Kind == runseat.EventLeft {
			lefts++
			if event.Left.Failure == nil || !strings.HasPrefix(*event.Left.Failure.Detail, scratchQuotaReason) {
				t.Fatalf("left %+v", event.Left)
			}
		}
	}
	if lefts != 1 {
		t.Fatalf("%d member.left events, want 1", lefts)
	}
}

func TestSeatUnderItsScratchQuotaRunsOn(t *testing.T) {
	session := partsSession(t, newWorkerExchange())
	host := session.host
	host.lifetime = session
	host.spec.Resources.ScratchBytes = 4 << 20
	host.quota = scratchQuota{interval: 5 * time.Millisecond, noSlack: true}
	writeFilled(t, filepath.Join(host.workspace, "state", "small"), 1<<20)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	host.watchScratch(ctx)
	host.spec.Resources.ScratchBytes = 0
	host.watchScratch(context.Background())
	if session.failed || len(host.state.Events) != 0 {
		t.Fatalf("a seat under its quota failed: %+v", host.state.Events)
	}
}

func TestPlainServeSeatOverItsScratchQuotaLeavesFailed(t *testing.T) {
	host := quotaHost(t)
	host.seat = runseat.Seat{RunID: "drun_serve", SeatID: "seat_serve", AttemptID: "att_quota", Lifetime: "session", Serve: &runseat.Serve{}}
	host.spec.Resources.ScratchBytes = 3 << 20
	host.quota = scratchQuota{interval: 10 * time.Millisecond, noSlack: true}
	serve := &seatServe{host: host}
	host.lifetime = serve
	writeFilled(t, filepath.Join(host.directory, "serve", "serve", "programs", "program.tgz"), 8<<20)
	writeFilled(t, filepath.Join(host.directory, "serve", "serve", "cache", strings.Repeat("d", 64), "files", "compiled"), 1<<20)
	if measure := measured(t, host, 3<<20); measure.over() {
		t.Fatalf("the runner's programs were counted: %d bytes", measure.used)
	}
	writeFilled(t, filepath.Join(host.directory, "serve", "serve", "services", "svc_1-1", "work", "out", "big"), 2<<20)
	host.watchScratch(context.Background())

	select {
	case <-host.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the serve seat over its scratch quota did not end")
	}
	var failure *seatFailure
	if !errors.As(host.endErr, &failure) || !strings.HasPrefix(failure.detail, scratchQuotaReason+":") {
		t.Fatalf("the serve seat ended with %v", host.endErr)
	}
	lefts := 0
	for _, event := range host.state.Events {
		if event.Kind == runseat.EventLeft && event.Left.Reason == "failed" &&
			strings.HasPrefix(*event.Left.Failure.Detail, scratchQuotaReason) {
			lefts++
		}
	}
	if lefts != 1 {
		t.Fatalf("%d member.left failed with the quota reason, want 1", lefts)
	}
}
