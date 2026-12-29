package runs

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func TestSupervisorRestartRebuildsTheRunPlane(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	action, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		plane.tasks, plane.workers)
	if err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)
	var supervisor atomic.Pointer[supervision.Planes]
	start := action.RunConnector().Supervised(func(err error) bool {
		if supervised := supervisor.Load(); supervised != nil {
			return supervised.Fail("runs", err)
		}
		return false
	})
	supervised, err := supervision.New(supervision.Config{Supervisor: planes.Config{MinBackoff: 10 * time.Millisecond}},
		supervision.Unit{Name: "runs", Start: start, Available: action.SetRunsAvailable})
	if err != nil {
		t.Fatal(err)
	}
	supervisor.Store(supervised)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		supervised.Stop()
	})
	if err := supervised.Start(ctx); err != nil {
		t.Fatal(err)
	}
	await := func(ok func(supervision.Status) bool) supervision.Status {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			status, _ := supervised.Status("runs")
			if ok(status) {
				return status
			}
			if time.Now().After(deadline) {
				t.Fatalf("runs plane: %+v", status)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	await(func(status supervision.Status) bool { return status.State == planes.StateReady })

	run.mu.Lock()
	run.seats[runSeatKey(restartRun, "seat_0")].lifetime, run.seats[runSeatKey(restartRun, "seat_0")].invocations = "task", nil
	run.mu.Unlock()
	invoke := &runcontrol.TaskInvoke{SeatID: "seat_0", InvocationID: "inv_1", Slot: "train", Self: runcontrol.Endpoint{Hotkey: "hotkey"},
		LeaseExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
	invoke.RunID = restartRun
	func() {
		defer run.contain("task_invoke")
		run.handleTaskInvoke(t.Context(), invoke)
	}()
	status := await(func(status supervision.Status) bool { return status.State == planes.StateReady && status.Restarts == 1 })
	if !strings.Contains(status.LastError, "task_invoke") || run.NeedsRebuild() || !action.RunsAvailable() {
		t.Fatalf("after the restart: %+v, needs rebuild %t, runs available %t", status, run.NeedsRebuild(), action.RunsAvailable())
	}
	run.closeOrphans(t.Context())
	if held := run.HeldWorkers(); len(held) != 2 {
		t.Fatalf("the rebuilt plane holds %v, want both Workers", held)
	}
	if cancelled := plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("the restart cancelled %v", cancelled)
	}

	if _, err := supervised.Act(ctx, "runs", supervision.ActionDisable); err != nil {
		t.Fatal(err)
	}
	if action.RunsAvailable() || run.Suspended() || len(run.HeldWorkers()) != 2 {
		t.Fatalf("disabled: runs available %t, suspended %t, holds %v", action.RunsAvailable(), run.Suspended(), run.HeldWorkers())
	}
	if _, err := supervised.Act(ctx, "runs", supervision.ActionEnable); err != nil {
		t.Fatal(err)
	}
	await(func(status supervision.Status) bool { return status.State == planes.StateReady })
	if !action.RunsAvailable() || len(run.HeldWorkers()) != 2 || len(plane.cancelled()) != 0 {
		t.Fatalf("enabled again: runs available %t, holds %v, cancelled %v", action.RunsAvailable(), run.HeldWorkers(), plane.cancelled())
	}
}

type supervisedRuns struct {
	plane      *restartPlane
	run        *RunConnector
	action     *ActionConnector
	supervised *supervision.Planes

	withdrawing atomic.Pointer[func()]
}

func newSupervisedRuns(t *testing.T) *supervisedRuns {
	t.Helper()
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	action, err := NewActionConnector(NATSConfig{Hotkey: "hotkey"}, ActionPolicy{Runtimes: []string{"oci"}, TrustLevels: []string{"verified"}},
		plane.tasks, plane.workers)
	if err != nil {
		t.Fatal(err)
	}
	action.AttachRunConnector(run)
	harness := &supervisedRuns{plane: plane, run: run, action: action}
	var supervisor atomic.Pointer[supervision.Planes]
	start := run.Supervised(func(err error) bool {
		if supervised := supervisor.Load(); supervised != nil {
			return supervised.Fail("runs", err)
		}
		return false
	})
	available := func(available bool) {
		action.SetRunsAvailable(available)
		if !available {
			if hook := harness.withdrawing.Swap(nil); hook != nil {
				(*hook)()
			}
		}
	}
	supervised, err := supervision.New(supervision.Config{Supervisor: planes.Config{MinBackoff: 10 * time.Millisecond}},
		supervision.Unit{Name: "runs", Start: start, Available: available})
	if err != nil {
		t.Fatal(err)
	}
	supervisor.Store(supervised)
	harness.supervised = supervised
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		supervised.Stop()
	})
	if err := supervised.Start(ctx); err != nil {
		t.Fatal(err)
	}
	harness.await(t, func(status supervision.Status) bool { return status.State == planes.StateReady })
	return harness
}

func (h *supervisedRuns) await(t *testing.T, ok func(supervision.Status) bool) supervision.Status {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _ := h.supervised.Status("runs")
		if ok(status) {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs plane: %+v", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *supervisedRuns) panicUnderLock(t *testing.T) {
	h.run.mu.Lock()
	seat := h.run.seats[runSeatKey(restartRun, "seat_0")]
	seat.lifetime, seat.invocations = "task", nil
	h.run.mu.Unlock()
	invoke := &runcontrol.TaskInvoke{SeatID: "seat_0", InvocationID: "inv_1", Slot: "train", Self: runcontrol.Endpoint{Hotkey: "hotkey"},
		LeaseExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
	invoke.RunID = restartRun
	func() {
		defer h.run.contain("task_invoke")
		h.run.handleTaskInvoke(t.Context(), invoke)
	}()
}

func TestPanicWhileDisabledRebuildsTheRunPlane(t *testing.T) {
	backoff := runRebuildMinBackoff
	runRebuildMinBackoff = 10 * time.Millisecond
	t.Cleanup(func() { runRebuildMinBackoff = backoff })
	h := newSupervisedRuns(t)
	if _, err := h.supervised.Act(t.Context(), "runs", supervision.ActionDisable); err != nil {
		t.Fatal(err)
	}
	h.panicUnderLock(t)
	deadline := time.Now().Add(5 * time.Second)
	for h.run.NeedsRebuild() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.run.NeedsRebuild() {
		t.Fatal("a disabled runs plane stays frozen after a panic")
	}
	if cancelled := h.plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("the rebuild cancelled %v", cancelled)
	}
}

func TestPanicWhileTheSupervisorStopsThePlaneRebuildsIt(t *testing.T) {
	backoff := runRebuildMinBackoff
	runRebuildMinBackoff = 10 * time.Millisecond
	t.Cleanup(func() { runRebuildMinBackoff = backoff })
	h := newSupervisedRuns(t)
	panicked := make(chan struct{})
	hook := func() {
		h.panicUnderLock(t)
		close(panicked)
	}
	h.withdrawing.Store(&hook)
	if _, err := h.supervised.Act(t.Context(), "runs", supervision.ActionDisable); err != nil {
		t.Fatal(err)
	}
	<-panicked
	deadline := time.Now().Add(5 * time.Second)
	for h.run.NeedsRebuild() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.run.NeedsRebuild() {
		t.Fatal("a panic while the supervisor stopped the runs plane left it frozen until the next enable")
	}
	if _, err := h.supervised.Act(t.Context(), "runs", supervision.ActionEnable); err != nil {
		t.Fatal(err)
	}
	status := h.await(t, func(status supervision.Status) bool { return status.State == planes.StateReady })
	if !h.action.RunsAvailable() || h.run.NeedsRebuild() || h.run.Suspended() || len(h.run.HeldWorkers()) != 2 {
		t.Fatalf("started again: %+v, runs available %t, needs rebuild %t, suspended %t, holds %v", status, h.action.RunsAvailable(),
			h.run.NeedsRebuild(), h.run.Suspended(), h.run.HeldWorkers())
	}
	if cancelled := h.plane.cancelled(); len(cancelled) != 0 {
		t.Fatalf("the rebuild cancelled %v", cancelled)
	}
}

func TestPanicOutsideTheLockIsNoCrash(t *testing.T) {
	h := newSupervisedRuns(t)
	for range 5 {
		func() {
			defer h.run.contain("seat_offer")
			panic("a poison message")
		}()
	}
	time.Sleep(100 * time.Millisecond)
	status, _ := h.supervised.Status("runs")
	if status.State != planes.StateReady || status.Restarts != 0 || status.Crashes != 0 || h.run.NeedsRebuild() {
		t.Fatalf("after panics outside the lock: %+v, needs rebuild %t", status, h.run.NeedsRebuild())
	}
}

func TestNoLeaseRenewedWhileFrozen(t *testing.T) {
	plane := newRestartPlane(t)
	run := plane.connector()
	plane.start(run)
	var heartbeats atomic.Int32
	run.requester = func(ctx context.Context, messageType string, message any) (any, error) {
		if messageType == "seat_heartbeat" {
			heartbeats.Add(1)
		}
		return plane.answer(ctx, messageType, message)
	}
	run.sendHeartbeat(t.Context())
	if heartbeats.Load() != 1 {
		t.Fatalf("%d heartbeats from a sound plane, want 1", heartbeats.Load())
	}
	run.life.rebuild.Store(true)
	run.sendHeartbeat(t.Context())
	if heartbeats.Load() != 1 {
		t.Fatal("a plane waiting for a rebuild with none coming renewed its leases")
	}
}
