package supervision

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/planes"
)

const DefaultDrainTimeout = 10 * time.Minute

const defaultIdlePoll = 2 * time.Second

type Families interface {
	AttachFamily(session.ControlFamily) error
	DetachFamily(session.ControlFamily) error
	Families() []session.ControlFamilyStatus
}

type Unit struct {
	Name string

	Planes []session.Plane

	Start func() error

	Stop func()

	Available func(bool)

	Features func() []string

	Warnings func() []string

	Idle func() bool

	KeepAttached []session.ControlFamily
}

type Config struct {
	Families Families

	Supervisor planes.Config

	IdlePoll time.Duration
}

type Planes struct {
	config     Config
	units      []*unit
	supervisor *planes.Supervisor
	logf       func(string, ...any)
}

type unit struct {
	Unit

	families, kept []session.ControlFamily

	mu sync.Mutex

	failures chan error
	stopping func() bool
}

var ErrUnknownPlane = errors.New("no such plane on this orchestrator")

func New(config Config, units ...Unit) (*Planes, error) {
	if config.Supervisor.DrainTimeout <= 0 {
		config.Supervisor.DrainTimeout = DefaultDrainTimeout
	}
	if config.IdlePoll <= 0 {
		config.IdlePoll = defaultIdlePoll
	}
	logf := config.Supervisor.Logf
	if logf == nil {
		logf = log.Printf
	}
	p := &Planes{config: config, logf: logf}
	configured := map[session.ControlFamily]bool{}
	if config.Families != nil {
		for _, status := range config.Families.Families() {
			configured[status.Family] = status.Configured
		}
	}
	descriptors := make([]planes.Plane, 0, len(units))
	for _, definition := range units {
		u := &unit{Unit: definition}
		for _, plane := range definition.Planes {
			for _, route := range plane.Routes() {
				switch {
				case !configured[route.Family] || slices.Contains(u.families, route.Family) || slices.Contains(u.kept, route.Family):
				case slices.Contains(definition.KeepAttached, route.Family):
					u.kept = append(u.kept, route.Family)
				default:
					u.families = append(u.families, route.Family)
				}
			}
		}
		p.units = append(p.units, u)
		descriptors = append(descriptors, planes.Plane{Descriptor: planes.Descriptor{Name: definition.Name}, Run: p.run(u)})
	}
	onChange := config.Supervisor.OnChange
	config.Supervisor.OnChange = func(change planes.Change) {
		p.logf("plane %s: %s -> %s (%s)", change.Plane, change.From, change.To, change.Reason)
		if onChange != nil {
			onChange(change)
		}
	}
	supervisor, err := planes.NewSupervisor(config.Supervisor, descriptors...)
	if err != nil {
		return nil, err
	}
	p.supervisor = supervisor
	return p, nil
}

func (p *Planes) Start(ctx context.Context) error {
	if err := p.supervisor.Start(ctx); err != nil {
		return err
	}
	names := make([]string, 0, len(p.units))
	for _, u := range p.units {
		names = append(names, u.Name)
	}
	return p.supervisor.EnableAll(names...)
}

func (p *Planes) Stop() { p.supervisor.Stop() }

func (p *Planes) run(u *unit) planes.RunFunc {
	return func(ctx context.Context, handle *planes.Handle) error {
		failures := make(chan error, 1)
		stopping := func() bool {
			select {
			case <-ctx.Done():
				return true
			case <-handle.Draining():
				return true
			default:
				return false
			}
		}
		u.mu.Lock()
		u.failures, u.stopping = failures, stopping
		u.mu.Unlock()
		defer func() {
			u.mu.Lock()
			u.failures, u.stopping = nil, nil
			u.mu.Unlock()
		}()

		defer p.withdraw(u)
		select {
		case <-handle.Draining():

			return p.waitIdle(ctx, u)
		default:
		}
		if err := p.restore(u); err != nil {
			return err
		}
		handle.Ready()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failures:
			return err
		case <-handle.Draining():
			p.withdraw(u)
			return p.waitIdle(ctx, u)
		}
	}
}

func (p *Planes) restore(u *unit) error {
	if u.Start != nil {
		if err := u.Start(); err != nil {
			return fmt.Errorf("start: %w", err)
		}
	}
	p.setFamilies(u, true)
	if u.Available != nil {
		u.Available(true)
	}
	return nil
}

func (p *Planes) withdraw(u *unit) {
	p.setFamilies(u, false)
	if u.Available != nil {
		u.Available(false)
	}
	if u.Stop != nil {
		u.Stop()
	}
}

func (p *Planes) setFamilies(u *unit, attached bool) {
	if p.config.Families == nil {
		return
	}
	for _, family := range u.families {
		var err error
		if attached {
			err = p.config.Families.AttachFamily(family)
		} else {
			err = p.config.Families.DetachFamily(family)
		}
		if err != nil {
			p.logf("plane %s: family %s: %v", u.Name, family, err)
		}
	}
}

func (p *Planes) waitIdle(ctx context.Context, u *unit) error {
	if u.Idle == nil {
		return nil
	}
	ticker := time.NewTicker(p.config.IdlePoll)
	defer ticker.Stop()
	for !u.Idle() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func (p *Planes) Fail(name string, err error) bool {
	u := p.unit(name)
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.failures == nil || u.stopping() {
		return false
	}
	select {
	case u.failures <- err:
	default:
	}
	return true
}

func (p *Planes) PlanePanic(panicked *session.PlanePanic) {
	for _, u := range p.units {
		if slices.Contains(u.Planes, panicked.Plane) {
			p.Fail(u.Name, panicked)
			return
		}
	}
}

func (p *Planes) unit(name string) *unit {
	for _, u := range p.units {
		if u.Name == name {
			return u
		}
	}
	return nil
}
