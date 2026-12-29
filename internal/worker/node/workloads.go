package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const (
	validateTimeout = 3 * time.Second

	maxPlaneLosses = 2
	suspectRun     = time.Minute
)

var ErrPlaneNotReady = errors.New("plane is not ready")

type notReadyError struct{ plane, why string }

func (e notReadyError) Error() string {
	if e.why != "" {
		return e.plane + " plane is not ready: " + e.why
	}
	return e.plane + " plane is not ready"
}
func (e notReadyError) Is(target error) bool { return target == ErrPlaneNotReady }

type Workloads struct {
	plane    string
	notReady error
	now      func() time.Time

	mu      sync.Mutex
	session *planeapi.Session
	notify  chan struct{}

	down    string
	running map[string]int

	extended map[string]domain.Spec

	draining bool
	state    func() planes.State

	idle []chan struct{}
}

func NewWorkloads(plane string) *Workloads {
	return &Workloads{plane: plane, notReady: notReadyError{plane: plane}, now: time.Now,
		notify: make(chan struct{}), running: map[string]int{}, extended: map[string]domain.Spec{}}
}

func (w *Workloads) Plane() string { return w.plane }

func (w *Workloads) NotReady() error { return w.notReady }

func (w *Workloads) Attach(session *planeapi.Session) {
	w.mu.Lock()
	w.session, w.down = session, ""
	w.changedLocked()
	w.mu.Unlock()
}

func (w *Workloads) Detach(session *planeapi.Session) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session != session {
		return
	}
	w.session = nil
	w.changedLocked()
}

func (w *Workloads) PlaneChanged(change planes.Change) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case change.To == planes.StateDraining:
		w.draining = true
		return
	case change.To == planes.StateQuarantined:
		w.down = "the " + w.plane + " plane is quarantined: " + change.Reason
	case change.To == planes.StateDisabled && change.Reason != planes.ReasonSupervisorStopped:
		w.down = "the " + w.plane + " plane is " + change.Reason
	case change.To == planes.StateStarting:
		w.down, w.draining = "", false
	default:
		return
	}
	w.changedLocked()
}

func (w *Workloads) changedLocked() {
	close(w.notify)
	w.notify = make(chan struct{})
}

func (w *Workloads) Current() *planeapi.Session {
	w.mu.Lock()
	session := w.session
	w.mu.Unlock()
	if session == nil {
		return nil
	}
	select {
	case <-session.Closing():
		return nil
	case <-session.Done():
		return nil
	default:
		return session
	}
}

func (w *Workloads) Validate(spec domain.Spec) error {
	w.mu.Lock()
	draining, state := w.draining, w.state
	w.mu.Unlock()
	if draining || (state != nil && state() == planes.StateDraining) {
		return notReadyError{plane: w.plane, why: "it is draining"}
	}
	session := w.Current()
	if session == nil {
		return w.notReady
	}
	ctx, cancel := context.WithTimeout(context.Background(), validateTimeout)
	defer cancel()
	return session.Validate(ctx, spec)
}

func (w *Workloads) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	w.track(spec.WorkloadID, 1)
	defer w.track(spec.WorkloadID, -1)
	defer w.forget(spec.Key())
	losses := 0
	for {
		session, err := w.wait(ctx)
		if err != nil {
			return domain.Result{}, err
		}
		started := w.now()
		result, err := session.Execute(ctx, w.latest(spec))
		if err == nil || !errors.Is(err, planeapi.ErrPlaneGone) || ctx.Err() != nil {
			return result, err
		}
		if suspect(err, w.now().Sub(started)) {
			losses++
		}
		if losses >= maxPlaneLosses {
			log.Printf("%s plane: %s %s took the plane down %d times (%v); it fails so the plane is not quarantined for it",
				w.plane, spec.Kind, spec.Key(), losses, err)
			return domain.Result{}, fmt.Errorf("the %s plane went away %d times because of this workload: %w", w.plane, losses, err)
		}
		log.Printf("%s plane: %s %s lost with the plane process (%v); it resumes once the plane is ready again", w.plane, spec.Kind, spec.Key(), err)
		ctx = delivery.WithResumed(ctx)
	}
}

func (w *Workloads) ExtendLease(spec domain.Spec, extension domain.Extension) (domain.Spec, error) {
	session := w.Current()
	if session == nil {
		return domain.Spec{}, w.notReady
	}
	ctx, cancel := context.WithTimeout(context.Background(), validateTimeout)
	defer cancel()
	extended, err := session.Extend(ctx, w.latest(spec), extension)
	if err != nil {
		return domain.Spec{}, err
	}
	w.mu.Lock()
	if w.running[spec.WorkloadID] > 0 {
		w.extended[spec.Key()] = extended
	}
	w.mu.Unlock()
	return extended, nil
}

func (w *Workloads) latest(spec domain.Spec) domain.Spec {
	w.mu.Lock()
	defer w.mu.Unlock()
	if extended, ok := w.extended[spec.Key()]; ok {
		return extended
	}
	return spec
}

func (w *Workloads) forget(key string) {
	w.mu.Lock()
	delete(w.extended, key)
	w.mu.Unlock()
}

func (w *Workloads) Running(workloadID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running[workloadID] > 0
}

func suspect(err error, ran time.Duration) bool {
	var lost *planeapi.LostError
	if errors.As(err, &lost) && lost.Attributed {
		return lost.Crashed
	}
	return ran < suspectRun
}

func (w *Workloads) wait(ctx context.Context) (*planeapi.Session, error) {
	for {
		w.mu.Lock()
		notify, down := w.notify, w.down
		w.mu.Unlock()
		if session := w.Current(); session != nil {
			return session, nil
		}
		if down != "" {
			return nil, errors.New(down)
		}
		select {
		case <-notify:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (w *Workloads) track(workloadID string, delta int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running[workloadID] += delta
	if w.running[workloadID] <= 0 {
		delete(w.running, workloadID)
	}
	if len(w.running) == 0 {
		for _, idle := range w.idle {
			close(idle)
		}
		w.idle = nil
	}
}

func (w *Workloads) Handler(kind domain.Kind) runtime.Handler {
	return kindHandler{kind: kind, workloads: w}
}

type kindHandler struct {
	kind      domain.Kind
	workloads *Workloads
}

func (h kindHandler) Kind() domain.Kind { return h.kind }

func (h kindHandler) Validate(spec domain.Spec) error {
	if spec.Kind != h.kind {
		return fmt.Errorf("the %s handler cannot validate %s", h.kind, spec.Kind)
	}
	return h.workloads.Validate(spec)
}

func (h kindHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	return h.workloads.Execute(ctx, spec)
}

func (h kindHandler) ExtendLease(spec domain.Spec, extension domain.Extension) (domain.Spec, error) {
	if spec.Kind != h.kind {
		return domain.Spec{}, fmt.Errorf("the %s handler cannot extend %s", h.kind, spec.Kind)
	}
	return h.workloads.ExtendLease(spec, extension)
}
