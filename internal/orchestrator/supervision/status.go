package supervision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/planes"
)

type Status struct {
	Name   string       `json:"name"`
	State  planes.State `json:"state"`
	Reason string       `json:"reason"`
	Since  time.Time    `json:"since"`

	Families     []session.ControlFamily `json:"families"`
	KeptFamilies []session.ControlFamily `json:"kept_families,omitempty"`

	Capabilities []string `json:"capabilities"`

	Advertised bool `json:"advertised"`

	Restarts  int    `json:"restarts"`
	Crashes   int    `json:"crashes"`
	LastError string `json:"last_error,omitempty"`

	Warnings []string `json:"warnings,omitempty"`
}

func (p *Planes) Snapshot() []Status {
	statuses := make([]Status, 0, len(p.units))
	for _, u := range p.units {
		status, _ := p.Status(u.Name)
		statuses = append(statuses, status)
	}
	return statuses
}

func (p *Planes) Status(name string) (Status, bool) {
	u := p.unit(name)
	if u == nil {
		return Status{}, false
	}
	current, _ := p.supervisor.Status(name)
	var warnings []string
	if u.Warnings != nil {
		warnings = u.Warnings()
	}
	return Status{Warnings: warnings, Name: name, State: current.State, Reason: current.Reason, Since: current.Since,
		Families: slices.Clone(u.families), KeptFamilies: slices.Clone(u.kept), Capabilities: u.capabilities(), Advertised: current.State == planes.StateReady,
		Restarts: current.Restarts, Crashes: current.RecentCrashes, LastError: current.LastError}, true
}

func (u *unit) capabilities() []string {
	capabilities := []string{}
	for _, plane := range u.Planes {
		taken := map[session.ControlFamily]bool{}
		for _, route := range plane.Routes() {
			if !taken[route.Family] && (slices.Contains(u.families, route.Family) || slices.Contains(u.kept, route.Family)) {
				taken[route.Family] = true
				capabilities = append(capabilities, plane.Capabilities(route.Family)...)
			}
		}
	}
	if u.Features != nil {
		capabilities = append(capabilities, u.Features()...)
	}
	slices.Sort(capabilities)
	return slices.Compact(capabilities)
}

const (
	ActionEnable  = "enable"
	ActionDisable = "disable"
	ActionDrain   = "drain"
)

var ErrUnknownAction = errors.New("unknown plane action (enable, disable or drain)")

func (p *Planes) Act(ctx context.Context, name, action string) (Status, error) {
	if p.unit(name) == nil {
		return Status{}, fmt.Errorf("%w: %s", ErrUnknownPlane, name)
	}
	var err error
	switch action {
	case ActionEnable:
		err = p.supervisor.Enable(name)
	case ActionDisable:
		err = p.supervisor.Disable(ctx, name)
	case ActionDrain:
		if err = p.supervisor.Drain(ctx, name); errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			err = nil
		}
	default:
		return Status{}, fmt.Errorf("%w: %q", ErrUnknownAction, action)
	}
	status, _ := p.Status(name)
	return status, err
}
