package node

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/server"
)

const ReasonDisabledAtStartup = "disabled at startup (--planes)"

func (h *Host) disableAtStart(names []string) error {
	for _, name := range names {
		if !h.hasSpec(name) {
			return fmt.Errorf("--planes: the Worker runs no %s plane process", name)
		}
		h.disabled[name] = true
	}
	return nil
}

func (h *Host) hasSpec(name string) bool {
	for _, spec := range h.specs {
		if spec.Name == name {
			return true
		}
	}
	return false
}

func (h *Host) enabledAtStart() []string {
	var names []string
	for _, name := range h.Names() {
		if !h.disabled[name] {
			names = append(names, name)
		}
	}
	return names
}

func (h *Host) placeInCgroup(config HostConfig, name string, process *Process) {
	if config.Cgroups == nil {
		return
	}
	logf := config.Logf
	if logf == nil {
		logf = log.Printf
	}
	cgroup, err := config.Cgroups.Plane(name, config.Limits[name])
	if err != nil {
		logf("plane %s: no cgroup of its own, it runs in the node's: %v", name, err)
		return
	}
	h.cgroups[name] = cgroup
	process.CgroupDir = cgroup.Path
	place := process.Place
	process.Place = func(pid int) error {
		if place != nil {
			if err := place(pid); err != nil {
				return err
			}
		}
		return cgroup.Place(pid)
	}
}

type nodeFace interface {
	watchState(func() planes.State)
	Idle() <-chan struct{}
	markDown(reason string)
}

func (w *Workloads) watchState(state func() planes.State) {
	w.mu.Lock()
	w.state = state
	w.mu.Unlock()
}

func (w *Workloads) Idle() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	idle := make(chan struct{})
	if len(w.running) == 0 {
		close(idle)
	} else {
		w.idle = append(w.idle, idle)
	}
	return idle
}

func (w *Workloads) markDown(reason string) {
	w.mu.Lock()
	w.down = "the " + w.plane + " plane is " + reason
	w.changedLocked()
	w.mu.Unlock()
}

func (m *MediaPlane) watchState(state func() planes.State) { m.workloads.watchState(state) }
func (m *MediaPlane) Idle() <-chan struct{}                { return m.workloads.Idle() }
func (m *MediaPlane) markDown(reason string)               { m.workloads.markDown(reason) }

func (h *Host) bindFaces() {
	for _, spec := range h.specs {
		face, ok := spec.Face.(nodeFace)
		if !ok {
			continue
		}
		name := spec.Name
		face.watchState(func() planes.State {
			status, _ := h.planes.Status(name)
			return status.State
		})
		h.processes[name].Idle = face.Idle
		if h.disabled[name] {
			face.markDown(ReasonDisabledAtStartup)
		}
	}
}

func (p *Process) started(pid int, born bool) {
	p.pid.Store(int64(pid))
	if p.Place == nil || born {
		return
	}
	if err := p.Place(pid); err != nil {
		log.Printf("plane %s: process %d stays in the node's cgroup: %v", p.Name, pid, err)
	}
}

func (p *Process) PID() int { return int(p.pid.Load()) }

func (p *Planes) Advertised(name string) []string {
	var advertised []string
	for _, capability := range p.Capabilities() {
		if p.owner[capability] == name {
			advertised = append(advertised, capability)
		}
	}
	return advertised
}

func (h *Host) Has(name string) bool {
	_, ok := h.processes[name]
	return ok
}

func (h *Host) Status(name string) (server.PlaneStatus, bool) {
	status, ok := h.planes.Status(name)
	if !ok {
		return server.PlaneStatus{}, false
	}
	reason := status.Reason
	if status.State == planes.StateDisabled && h.disabled[name] && reason == "not enabled" {
		reason = ReasonDisabledAtStartup
	}
	report := server.PlaneStatus{Name: name, Mode: server.PlaneModeProcess, State: string(status.State), Reason: reason,
		Since: status.Since, Capabilities: nonNil(status.Capabilities), Advertised: nonNil(h.planes.Advertised(name)),
		Restarts: status.Restarts, Crashes: status.RecentCrashes, LastError: status.LastError,
		PID: h.processes[name].PID(), Operable: true}
	if cgroup := h.cgroups[name]; cgroup != nil {
		report.Cgroup, report.MemoryMax, report.CPUMax = cgroup.Path, cgroup.Limits.MemoryBytes, cgroup.Limits.CPUMillis
	}
	return report, true
}

func (h *Host) Statuses() []server.PlaneStatus {
	statuses := make([]server.PlaneStatus, 0, len(h.specs))
	for _, name := range h.Names() {
		if status, ok := h.Status(name); ok {
			statuses = append(statuses, status)
		}
	}
	return statuses
}

func (h *Host) Enable(name string) error {
	if !h.Has(name) {
		return fmt.Errorf("%w: %s", server.ErrUnknownPlane, name)
	}
	return h.planes.supervisor.Enable(name)
}

func (h *Host) Disable(ctx context.Context, name string) error {
	if !h.Has(name) {
		return fmt.Errorf("%w: %s", server.ErrUnknownPlane, name)
	}
	return h.planes.supervisor.Disable(ctx, name)
}

func (h *Host) Drain(ctx context.Context, name string, timeout time.Duration) error {
	if !h.Has(name) {
		return fmt.Errorf("%w: %s", server.ErrUnknownPlane, name)
	}
	return h.planes.supervisor.DrainWithin(ctx, name, timeout)
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return slices.Clone(values)
}
