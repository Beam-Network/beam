package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
)

type Config struct {
	Capabilities []string

	Supervisor planes.Config

	ReleaseAfter time.Duration

	Logf func(format string, args ...any)
}

type Planes struct {
	supervisor   *planes.Supervisor
	capabilities []string
	owner        map[string]string
	releaseAfter time.Duration
	logf         func(format string, args ...any)
	changed      chan struct{}

	mu        sync.Mutex
	notify    chan struct{}
	listeners []func(planes.Change)
	released  map[string]*time.Timer

	withdrawn map[string]bool
}

func NewPlanes(config Config, list ...planes.Plane) (*Planes, error) {
	p := &Planes{capabilities: append([]string(nil), config.Capabilities...), owner: map[string]string{},
		releaseAfter: config.ReleaseAfter, logf: config.Logf, changed: make(chan struct{}, 1),
		notify: make(chan struct{}), released: map[string]*time.Timer{}, withdrawn: map[string]bool{}}
	if p.logf == nil {
		p.logf = log.Printf
	}
	if p.releaseAfter == 0 {
		p.releaseAfter = config.Supervisor.QuarantineWindow
		if p.releaseAfter <= 0 {
			p.releaseAfter = planes.DefaultQuarantineWindow
		}
	}
	for _, plane := range list {
		for _, capability := range plane.Capabilities {
			p.owner[capability] = plane.Name
		}
	}
	supervisorConfig := config.Supervisor
	supervisorConfig.OnChange = p.onChange

	supervisorConfig.RestartToDrain = true
	if supervisorConfig.Logf == nil {
		supervisorConfig.Logf = p.logf
	}
	supervisor, err := planes.NewSupervisor(supervisorConfig, list...)
	if err != nil {
		return nil, err
	}
	p.supervisor = supervisor
	return p, nil
}

func (p *Planes) OnChange(listener func(planes.Change)) {
	p.mu.Lock()
	p.listeners = append(p.listeners, listener)
	p.mu.Unlock()
}

func (p *Planes) Start(ctx context.Context) error { return p.supervisor.Start(ctx) }

func (p *Planes) Enable(names ...string) error { return p.supervisor.EnableAll(names...) }

func (p *Planes) Stop() {
	p.supervisor.Stop()
	p.mu.Lock()
	for name, timer := range p.released {
		timer.Stop()
		delete(p.released, name)
	}
	p.mu.Unlock()
}

func (p *Planes) Status(name string) (planes.Status, bool) { return p.supervisor.Status(name) }

func (p *Planes) Capabilities() []string {
	ready := map[string]bool{}
	p.mu.Lock()
	for _, status := range p.supervisor.Snapshot() {
		ready[status.Name] = status.State == planes.StateReady && !p.withdrawn[status.Name]
	}
	p.mu.Unlock()
	advertised := make([]string, 0, len(p.capabilities))
	for _, capability := range p.capabilities {
		if plane, owned := p.owner[capability]; !owned || ready[plane] {
			advertised = append(advertised, capability)
		}
	}
	return advertised
}

func (p *Planes) Withdraw(name string) {
	p.mu.Lock()
	already := p.withdrawn[name]
	p.withdrawn[name] = true
	p.mu.Unlock()
	if already {
		return
	}
	p.logf("plane %s: gone, withdrawn; capabilities=%s", name, strings.Join(p.Capabilities(), ","))
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *Planes) Restore(name string) {
	p.mu.Lock()
	delete(p.withdrawn, name)
	p.mu.Unlock()
}

func (p *Planes) Changed() <-chan struct{} { return p.changed }

func (p *Planes) WaitReady(ctx context.Context, name string, retries int) error {
	for {
		p.mu.Lock()
		notify := p.notify
		p.mu.Unlock()
		status, ok := p.supervisor.Status(name)
		if !ok {
			return fmt.Errorf("no plane is named %s", name)
		}
		switch {
		case status.State == planes.StateReady:
			return nil
		case status.State == planes.StateQuarantined || status.RecentCrashes > retries:
			if status.LastError != "" {
				return errors.New(status.LastError)
			}
			return fmt.Errorf("%s plane did not start", name)
		case status.State == planes.StateDisabled:
			return fmt.Errorf("%s plane is disabled: %s", name, status.Reason)
		}
		select {
		case <-notify:
		case <-ctx.Done():
			return fmt.Errorf("%s plane is not ready: %w", name, ctx.Err())
		}
	}
}

func (p *Planes) onChange(change planes.Change) {
	advertised := p.Capabilities()
	p.logf("plane %s: %s -> %s (%s); capabilities=%s", change.Plane, change.From, change.To, change.Reason,
		strings.Join(advertised, ","))
	select {
	case p.changed <- struct{}{}:
	default:
	}
	p.mu.Lock()
	close(p.notify)
	p.notify = make(chan struct{})
	listeners := append([]func(planes.Change){}, p.listeners...)
	if change.To == planes.StateQuarantined && p.releaseAfter > 0 {
		p.scheduleReleaseLocked(change.Plane)
	}
	p.mu.Unlock()
	for _, listener := range listeners {
		listener(change)
	}
}

func (p *Planes) scheduleReleaseLocked(name string) {
	if timer := p.released[name]; timer != nil {
		timer.Stop()
	}
	p.logf("plane %s quarantined: enabled again in %s", name, p.releaseAfter)
	p.released[name] = time.AfterFunc(p.releaseAfter, func() {
		p.mu.Lock()
		delete(p.released, name)
		p.mu.Unlock()
		if status, ok := p.supervisor.Status(name); !ok || status.State != planes.StateQuarantined {
			return
		}
		if err := p.supervisor.Enable(name); err != nil && !errors.Is(err, planes.ErrStopped) {
			p.logf("plane %s: enable after quarantine: %v", name, err)
		}
	})
}
