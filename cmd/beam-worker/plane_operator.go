package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/worker/node"
	computeplane "github.com/Beam-Network/beam/internal/worker/planes/compute"
	mediaplane "github.com/Beam-Network/beam/internal/worker/planes/media"
	roomsplane "github.com/Beam-Network/beam/internal/worker/planes/rooms"
	transferplane "github.com/Beam-Network/beam/internal/worker/planes/transfer"
	tunnelsplane "github.com/Beam-Network/beam/internal/worker/planes/tunnels"
	"github.com/Beam-Network/beam/internal/worker/server"
	"github.com/Beam-Network/beam/internal/workload/contracts"
)

type workerPlane struct {
	name string
	owns func(capability string) bool
}

var workerPlanes = []workerPlane{
	{name: transferplane.PlaneName, owns: func(capability string) bool {
		return len(transferplane.Capabilities([]string{capability})) == 1
	}},
	{name: roomsplane.PlaneName, owns: roomsplane.Owns},
	{name: computeplane.PlaneName, owns: func(capability string) bool {
		return len(computePlaneCapabilities([]string{capability})) == 1
	}},
	{name: mediaplane.PlaneName, owns: func(capability string) bool {
		return capability == "room.media" || strings.HasPrefix(capability, "room.media.")
	}},
	{name: tunnelsplane.PlaneName, owns: func(capability string) bool {
		return len(tunnelsplane.Capabilities([]string{capability})) == 1
	}},
}

func findWorkerPlane(name string) (workerPlane, bool) {
	for _, plane := range workerPlanes {
		if plane.name == name {
			return plane, true
		}
	}
	return workerPlane{}, false
}

func workerPlaneNames() string {
	names := make([]string, 0, len(workerPlanes))
	for _, plane := range workerPlanes {
		names = append(names, plane.name)
	}
	return strings.Join(names, ", ")
}

func (p workerPlane) owned(capabilities []string) []string {
	var owned []string
	for _, capability := range capabilities {
		if p.owns(capability) {
			owned = append(owned, capability)
		}
	}
	return owned
}

type startupPlanes struct {
	processOff []string

	integratedOff map[string][]string
}

func (rt *workerRuntime) applyStartupPlanes() {
	ops := rt.flags.planeOps
	if err := ops.parse(); err != nil {
		log.Fatal(err)
	}
	rt.startup = startupPlanes{integratedOff: map[string][]string{}}
	for _, plane := range workerPlanes {
		if !ops.off[plane.name] {
			continue
		}
		if rt.runsAsProcess(plane.name) {
			rt.startup.processOff = append(rt.startup.processOff, plane.name)
			log.Printf("plane %s: disabled at startup (--planes); enable it with beam-worker plane enable %s", plane.name, plane.name)
			continue
		}
		owned := plane.owned(rt.capabilities)
		rt.startup.integratedOff[plane.name] = owned
		rt.capabilities = slices.DeleteFunc(rt.capabilities, plane.owns)
		if plane.name == mediaplane.PlaneName {

			rt.mediaConfig = mediaplane.Config{}
		}
		log.Printf("plane %s: disabled at startup (--planes); its capabilities are not advertised: %s", plane.name, listOrNone(owned))
	}
}

func (rt *workerRuntime) runsAsProcess(name string) bool {
	f := rt.flags
	switch name {
	case transferplane.PlaneName:
		return f.transferPlane == "process" &&
			(transferplane.ConfigFor(rt.capabilities).Hosted() || contains(rt.capabilities, contracts.StorageProbeRelayCapability))
	case tunnelsplane.PlaneName:
		return f.tunnelsPlane == "process" && tunnelsplane.ConfigFor(rt.capabilities, false, false).Hosted()
	case mediaplane.PlaneName:
		return f.mediaPlane == "process" && rt.mediaConfig.Hosted()
	case roomsplane.PlaneName:
		plane, _, err := resolveRoomsPlane(f, rt.capabilities)
		return err == nil && plane.mode == roomsPlaneProcess
	case computeplane.PlaneName:
		mode, err := computePlaneMode(f, rt.capabilities)
		return err == nil && mode == computePlaneProcess
	}
	return false
}

func (rt *workerRuntime) checkStartupPlanes() {
	for _, name := range rt.startup.processOff {
		if !slices.ContainsFunc(rt.host.planes, func(spec node.PlaneSpec) bool { return spec.Name == name }) {
			log.Fatalf("--planes %s=off: the %s plane was expected to run as a process but runs in the Worker process", name, name)
		}
	}
}

func (rt *workerRuntime) planeCgroups() (*node.Cgroups, map[string]node.PlaneLimits) {
	ops := rt.flags.planeOps
	if ops.cgroups == planeCgroupsOff || len(rt.host.planes) == 0 {
		return nil, nil
	}
	cgroups, err := node.DetectCgroups(node.CgroupConfig{Root: os.Getenv("BEAM_WORKER_CGROUP_ROOT"),
		SelfCgroup: os.Getenv("BEAM_WORKER_SELF_CGROUP")})
	if err != nil {
		if goruntime.GOOS == "linux" {
			log.Printf("plane cgroups: %v; the plane processes run in the Worker's cgroup (docs/worker.md, One cgroup per plane)", err)
		} else {
			log.Printf("plane cgroups: --plane-cgroups %s needs Linux; the plane processes run in the Worker's process tree as before", ops.cgroups)
		}
		return nil, nil
	}
	capacity := rt.governor.Snapshot().Capacity
	limits := map[string]node.PlaneLimits{}
	var described []string
	for _, spec := range rt.host.planes {
		limit := node.PlaneLimits{MemoryBytes: capacity.MemoryBytes, CPUMillis: capacity.CPUMillis}
		if value, ok := ops.memoryLimits[spec.Name]; ok {
			limit.MemoryBytes = max(value, 0)
		}
		if value, ok := ops.cpuLimits[spec.Name]; ok {
			limit.CPUMillis = max(value, 0)
		}
		limits[spec.Name] = limit
		described = append(described, fmt.Sprintf("%s memory.max=%s cpu.max=%s", spec.Name,
			limitText(limit.MemoryBytes, ""), limitText(limit.CPUMillis, "m")))
	}
	log.Printf("plane cgroups: under %s (%s): %s", cgroups.Dir(), strings.Join(cgroups.Controllers(), ","), strings.Join(described, "; "))
	return cgroups, limits
}

func limitText(value int64, unit string) string {
	if value <= 0 {
		return "max"
	}
	return strconv.FormatInt(value, 10) + unit
}

type planeOperator struct {
	host atomic.Pointer[node.Host]

	processes []node.PlaneSpec

	capabilities []string

	integratedOff map[string][]string
	processOff    []string

	drainTimeout time.Duration
}

const drainStopMargin = 30 * time.Second

func (rt *workerRuntime) newPlaneOperator() *planeOperator {
	operator := &planeOperator{processes: slices.Clone(rt.host.planes), capabilities: slices.Clone(rt.capabilities),
		integratedOff: rt.startup.integratedOff, processOff: rt.startup.processOff}
	if rt.flags.planeOps != nil {
		operator.drainTimeout = rt.flags.planeOps.drainTimeout
	}
	rt.operator = operator
	return operator
}

func (o *planeOperator) isProcess(name string) bool {
	return slices.ContainsFunc(o.processes, func(spec node.PlaneSpec) bool { return spec.Name == name })
}

func (o *planeOperator) status(name string) (server.PlaneStatus, bool) {
	plane, known := findWorkerPlane(name)
	if !known {
		return server.PlaneStatus{}, false
	}
	if o.isProcess(name) {
		if host := o.host.Load(); host != nil {
			return host.Status(name)
		}
		for _, spec := range o.processes {
			if spec.Name == name && slices.Contains(o.processOff, name) {
				return server.PlaneStatus{Name: name, Mode: server.PlaneModeProcess, State: "disabled",
					Reason: node.ReasonDisabledAtStartup, Capabilities: nonEmpty(spec.Capabilities), Advertised: []string{}}, true
			}
			if spec.Name == name {
				return server.PlaneStatus{Name: name, Mode: server.PlaneModeProcess, State: "starting",
					Reason: "the Worker is starting its planes", Capabilities: nonEmpty(spec.Capabilities), Advertised: []string{}}, true
			}
		}
	}
	if owned, off := o.integratedOff[name]; off {
		return server.PlaneStatus{Name: name, Mode: server.PlaneModeIntegrated, State: "disabled",
			Reason: node.ReasonDisabledAtStartup, Capabilities: nonEmpty(owned), Advertised: []string{}}, true
	}
	owned := plane.owned(o.capabilities)
	if len(owned) == 0 {
		return server.PlaneStatus{}, false
	}
	return server.PlaneStatus{Name: name, Mode: server.PlaneModeIntegrated, State: "ready",
		Reason: "runs in the Worker process", Capabilities: owned, Advertised: slices.Clone(owned)}, true
}

func nonEmpty(values []string) []string {
	if values == nil {
		return []string{}
	}
	return slices.Clone(values)
}

func (o *planeOperator) PlaneStatuses() []server.PlaneStatus {
	statuses := []server.PlaneStatus{}
	for _, plane := range workerPlanes {
		if status, ok := o.status(plane.name); ok {
			statuses = append(statuses, status)
		}
	}
	return statuses
}

func (o *planeOperator) operable(name string) (*node.Host, server.PlaneStatus, error) {
	status, ok := o.status(name)
	if !ok {
		return nil, status, fmt.Errorf("%w: %s (planes: %s)", server.ErrUnknownPlane, name, workerPlaneNames())
	}
	if status.Mode != server.PlaneModeProcess {
		if _, off := o.integratedOff[name]; off {
			return nil, status, fmt.Errorf("%w: the %s plane runs in the Worker process and was disabled at startup (--planes); restart the Worker without %s=off to enable it",
				server.ErrPlaneNotOperable, name, name)
		}
		return nil, status, fmt.Errorf("%w: the %s plane runs in the Worker process (integrated); restart the Worker with --planes %s=off to disable it",
			server.ErrPlaneNotOperable, name, name)
	}
	host := o.host.Load()
	if host == nil {
		return nil, status, fmt.Errorf("%w: the Worker is still starting its planes", server.ErrPlaneNotOperable)
	}
	return host, status, nil
}

func (o *planeOperator) EnablePlane(name string) (server.PlaneStatus, error) {
	host, status, err := o.operable(name)
	if err != nil {
		return status, err
	}
	err = host.Enable(name)
	status, _ = host.Status(name)
	return status, err
}

func (o *planeOperator) DisablePlane(ctx context.Context, name string) (server.PlaneStatus, error) {
	host, status, err := o.operable(name)
	if err != nil {
		return status, err
	}
	err = host.Disable(ctx, name)
	status, _ = host.Status(name)
	return status, err
}

func (o *planeOperator) DrainPlane(ctx context.Context, name string, timeout time.Duration, wait bool) (server.PlaneStatus, bool, error) {
	host, status, err := o.operable(name)
	if err != nil {
		return status, false, err
	}
	if wait {

		bound := timeout
		if bound <= 0 {
			bound = o.drainTimeout
		}
		if bound <= 0 {
			bound = defaultPlaneDrainTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, bound+drainStopMargin)
		defer cancel()
	} else {

		started, cancel := context.WithCancel(ctx)
		cancel()
		ctx = started
	}
	err = host.Drain(ctx, name, timeout)
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		err = nil
	}
	status, _ = host.Status(name)
	return status, err == nil && status.State != "disabled", err
}
