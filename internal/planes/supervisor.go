package planes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"
)

const (
	DefaultMinBackoff        = time.Second
	DefaultMaxBackoff        = 30 * time.Second
	DefaultQuarantineCrashes = 3
	DefaultQuarantineWindow  = 10 * time.Minute
	DefaultDrainTimeout      = 30 * time.Second
)

const (
	ReasonDisabled          = "disabled"
	ReasonDrained           = "drained"
	ReasonSupervisorStopped = "supervisor stopped"
)

type RunFunc func(ctx context.Context, handle *Handle) error

type Plane struct {
	Descriptor
	Run RunFunc
}

type Config struct {
	Clock Clock

	MinBackoff, MaxBackoff time.Duration

	QuarantineCrashes int
	QuarantineWindow  time.Duration

	DrainTimeout time.Duration

	RestartToDrain bool

	OnChange func(Change)

	Logf func(format string, args ...any)
}

type Change struct {
	Plane    string
	From, To State
	Reason   string
	At       time.Time

	Capabilities []string
}

type Status struct {
	Name         string
	State        State
	Reason       string
	Since        time.Time
	Capabilities []string

	Restarts int

	RecentCrashes int

	LastError string
}

type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

var (
	ErrNotStarted = errors.New("plane supervisor is not started")
	ErrStopped    = errors.New("plane supervisor is stopped")
)

type Supervisor struct {
	config Config
	order  []string

	mu          sync.Mutex
	planes      map[string]*entry
	started     bool
	closing     bool
	base        context.Context
	cancelBase  context.CancelFunc
	changed     chan struct{}
	pending     []Change
	final       bool
	notify      chan struct{}
	emitterDone chan struct{}
}

type entry struct {
	plane     Plane
	state     State
	reason    string
	since     time.Time
	lastError string
	restarts  int
	crashes   []time.Time
	life      *lifetime
}

type lifetime struct {
	ctx     context.Context
	cancel  context.CancelFunc
	drain   chan struct{}
	done    chan struct{}
	stop    string
	attempt int

	drainArm int
}

func NewSupervisor(config Config, planes ...Plane) (*Supervisor, error) {
	if config.Clock == nil {
		config.Clock = SystemClock()
	}
	if config.MinBackoff <= 0 {
		config.MinBackoff = DefaultMinBackoff
	}
	if config.MaxBackoff <= 0 {
		config.MaxBackoff = DefaultMaxBackoff
	}
	if config.MaxBackoff < config.MinBackoff {
		config.MaxBackoff = config.MinBackoff
	}
	if config.QuarantineCrashes <= 0 {
		config.QuarantineCrashes = DefaultQuarantineCrashes
	}
	if config.QuarantineWindow <= 0 {
		config.QuarantineWindow = DefaultQuarantineWindow
	}
	if config.DrainTimeout <= 0 {
		config.DrainTimeout = DefaultDrainTimeout
	}
	if config.Logf == nil {
		config.Logf = log.Printf
	}
	s := &Supervisor{config: config, planes: map[string]*entry{}, changed: make(chan struct{}),
		notify: make(chan struct{}, 1), emitterDone: make(chan struct{})}
	var problems []error
	now := config.Clock.Now()
	for _, plane := range planes {
		if err := plane.Descriptor.Check(); err != nil {
			problems = append(problems, fmt.Errorf("plane %s: %w", plane.Name, err))
		}
		if plane.Run == nil {
			problems = append(problems, fmt.Errorf("plane %s: no run function", plane.Name))
		}
		if _, duplicate := s.planes[plane.Name]; duplicate {
			problems = append(problems, fmt.Errorf("plane %s: two planes share this name", plane.Name))
			continue
		}
		plane.Descriptor = cloneDescriptor(plane.Descriptor)
		s.planes[plane.Name] = &entry{plane: plane, state: StateDisabled, reason: "not enabled", since: now}
		s.order = append(s.order, plane.Name)
	}
	for _, name := range s.order {
		for _, dependency := range s.planes[name].plane.DependsOn {
			if _, ok := s.planes[dependency]; !ok {
				problems = append(problems, fmt.Errorf("plane %s: depends on unknown plane %s", name, dependency))
			}
		}
	}
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	return s, nil
}

func (s *Supervisor) Descriptors() []Descriptor {
	descriptors := make([]Descriptor, 0, len(s.order))
	for _, name := range s.order {
		descriptors = append(descriptors, cloneDescriptor(s.planes[name].plane.Descriptor))
	}
	return descriptors
}

func (s *Supervisor) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("plane supervisor is already started")
	}
	s.started = true
	s.base, s.cancelBase = context.WithCancel(ctx)
	s.mu.Unlock()
	go s.emit()
	go s.close()
	return nil
}

func (s *Supervisor) Stop() {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		return
	}
	s.cancelBase()
	<-s.emitterDone
}

func (s *Supervisor) EnableAll(names ...string) error {
	s.mu.Lock()
	active := s.activeLocked()
	s.mu.Unlock()
	descriptors := s.Descriptors()
	for index := range descriptors {
		if slices.Contains(active, descriptors[index].Name) {
			descriptors[index].Requirements = nil
		}
	}
	if err := startingFailures(Validate(descriptors, append(active, names...)), names, active); err != nil {
		return err
	}
	var enabled []string
	for _, name := range s.dependencyOrder(names) {
		if slices.Contains(active, name) {
			continue
		}
		if err := s.Enable(name); err != nil {
			for _, previous := range slices.Backward(enabled) {
				if rollbackErr := s.Disable(context.Background(), previous); rollbackErr != nil {
					s.config.Logf("plane %s: disable after a failed EnableAll: %v", previous, rollbackErr)
				}
			}
			return err
		}
		enabled = append(enabled, name)
	}
	return nil
}

func (s *Supervisor) Enable(name string) error {
	s.mu.Lock()
	e, err := s.enableEntryLocked(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if e.state == StateDraining {
		s.mu.Unlock()
		return fmt.Errorf("plane %s is draining; enable it once it is disabled", name)
	}
	if e.state.Running() {
		s.mu.Unlock()
		return nil
	}
	descriptor := e.plane.Descriptor
	s.mu.Unlock()

	failures := descriptor.checkRequirements()

	s.mu.Lock()
	defer s.mu.Unlock()
	if e, err = s.enableEntryLocked(name); err != nil {
		return err
	}
	if e.state.Running() {
		return nil
	}
	failures = append(failures, s.runtimeConflictsLocked(descriptor)...)
	if len(failures) > 0 {
		return &ValidationError{Failures: failures}
	}
	if e.state == StateQuarantined {
		e.crashes, e.restarts, e.lastError = nil, 0, ""
	} else {
		e.restarts = 0
	}
	ctx, cancel := context.WithCancel(s.base)
	life := &lifetime{ctx: ctx, cancel: cancel, drain: make(chan struct{}), done: make(chan struct{})}
	e.life = life
	s.transitionLocked(e, StateStarting, "enabled")
	go s.supervise(e, life)
	return nil
}

func (s *Supervisor) Disable(ctx context.Context, name string) error {
	s.mu.Lock()
	e, err := s.entryLocked(name)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if s.stoppingLocked() {
		s.mu.Unlock()
		return ErrStopped
	}
	switch e.state {
	case StateDisabled:
		s.mu.Unlock()
		return nil
	case StateQuarantined:
		s.transitionLocked(e, StateDisabled, ReasonDisabled)
		s.mu.Unlock()
		return nil
	}
	if e.state != StateDraining {
		if err := s.dependentsLocked(name); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	life := e.life
	life.stop = ReasonDisabled
	life.cancel()
	s.mu.Unlock()
	return wait(ctx, life.done)
}

func (s *Supervisor) Status(name string) (Status, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.planes[name]
	if e == nil {
		return Status{}, false
	}
	return s.statusLocked(e), true
}

func (s *Supervisor) Snapshot() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	statuses := make([]Status, 0, len(s.order))
	for _, name := range s.order {
		statuses = append(statuses, s.statusLocked(s.planes[name]))
	}
	return statuses
}

func (s *Supervisor) ReadyCapabilities() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyCapabilitiesLocked()
}

type Handle struct {
	s       *Supervisor
	entry   *entry
	life    *lifetime
	attempt int
	readyAt time.Time
}

func (h *Handle) Name() string { return h.entry.plane.Name }

func (h *Handle) Attempt() int { return h.attempt }

func (h *Handle) Ready() {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if h.entry.life != h.life || h.life.attempt != h.attempt || h.life.stop != "" || h.entry.state != StateStarting {
		return
	}
	h.readyAt = s.config.Clock.Now()
	s.transitionLocked(h.entry, StateReady, "ready")
}

func (h *Handle) Draining() <-chan struct{} { return h.life.drain }
