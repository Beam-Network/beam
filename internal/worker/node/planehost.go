package node

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
)

const MediaEnvironmentPrefix = "BEAM_MEDIA_"

type Face interface {
	Attach(*planeapi.Session)

	Detach(*planeapi.Session)

	PlaneChanged(planes.Change)
}

var _ Face = (*Workloads)(nil)

type PlaneSpec struct {
	Name string

	Capabilities []string

	Listeners []planes.Listener

	Config func() (any, error)

	EnvironmentPrefixes []string

	Environment []string

	Face Face

	Hooks planeapi.SessionHooks
}

type HostConfig struct {
	Capabilities []string

	SocketDir string

	Supervisor   planes.Config
	ReleaseAfter time.Duration
	Logf         func(format string, args ...any)

	StartupRetries int

	Process func(*Process)

	Disabled []string

	Cgroups *Cgroups
	Limits  map[string]PlaneLimits
}

type Host struct {
	planes    *Planes
	specs     []PlaneSpec
	processes map[string]*Process
	retries   int

	disabled map[string]bool
	cgroups  map[string]*PlaneCgroup
}

func NewHost(config HostConfig, specs ...PlaneSpec) (*Host, error) {
	host := &Host{specs: slices.Clone(specs), processes: map[string]*Process{}, retries: config.StartupRetries,
		disabled: map[string]bool{}, cgroups: map[string]*PlaneCgroup{}}
	if err := host.disableAtStart(config.Disabled); err != nil {
		return nil, err
	}
	var list []planes.Plane
	for _, spec := range specs {
		if spec.Face == nil {
			return nil, fmt.Errorf("the %s plane has no node face", spec.Name)
		}
		for _, prefix := range spec.EnvironmentPrefixes {
			if !allowedEnvironmentPrefix(spec.Name, prefix) {
				return nil, fmt.Errorf("the %s plane's environment prefix %q is neither BEAM_%s_ nor one listed for it",
					spec.Name, prefix, strings.ToUpper(spec.Name))
			}
		}
		name, face := spec.Name, spec.Face
		process := &Process{Name: name, SocketDir: config.SocketDir, Config: spec.Config,
			EnvironmentPrefixes: spec.EnvironmentPrefixes, ExtraEnvironment: slices.Clone(spec.Environment), Hooks: spec.Hooks,
			Attach: face.Attach, Detach: face.Detach,
			Withdraw: func() { host.planes.Withdraw(name) },
			Restore:  func() { host.planes.Restore(name) }}
		if config.Process != nil {
			config.Process(process)
		}
		host.processes[name] = process
		host.placeInCgroup(config, name, process)
		list = append(list, planes.Plane{Descriptor: planes.Descriptor{Name: name,
			Capabilities: slices.Clone(spec.Capabilities), Listeners: slices.Clone(spec.Listeners)}, Run: process.Run})
	}
	nodePlanes, err := NewPlanes(Config{Capabilities: config.Capabilities, Supervisor: config.Supervisor,
		ReleaseAfter: config.ReleaseAfter, Logf: config.Logf}, list...)
	if err != nil {
		return nil, err
	}
	host.planes = nodePlanes
	host.bindFaces()
	for _, spec := range specs {
		name, face := spec.Name, spec.Face
		nodePlanes.OnChange(func(change planes.Change) {
			if change.Plane == name {
				face.PlaneChanged(change)
			}
		})
	}
	return host, nil
}

func (h *Host) Planes() *Planes { return h.planes }

func (h *Host) Names() []string {
	names := make([]string, 0, len(h.specs))
	for _, spec := range h.specs {
		names = append(names, spec.Name)
	}
	return names
}

func (h *Host) Start(ctx context.Context) error {
	if len(h.specs) == 0 {
		return nil
	}
	if err := h.planes.Start(ctx); err != nil {
		return err
	}
	enabled := h.enabledAtStart()
	if err := h.planes.Enable(enabled...); err != nil {
		return err
	}
	readyTimeout := time.Duration(0)
	for _, process := range h.processes {
		timeout := process.ReadyTimeout
		if timeout <= 0 {
			timeout = DefaultReadyTimeout
		}
		readyTimeout = max(readyTimeout, timeout)
	}
	waitContext, cancel := context.WithTimeout(ctx, time.Duration(h.retries+1)*readyTimeout+10*time.Second)
	defer cancel()
	for _, name := range enabled {
		if err := h.planes.WaitReady(waitContext, name, h.retries); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
	return nil
}

func (h *Host) Stop() { h.planes.Stop() }
