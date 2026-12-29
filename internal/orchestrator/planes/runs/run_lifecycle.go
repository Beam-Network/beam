package runs

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
)

var (
	runRebuildMinBackoff = time.Second
	runRebuildMaxBackoff = 30 * time.Second

	runStopWait = actionAckDeadline + 5*time.Second
)

type planeLife struct {
	ops sync.Mutex

	mu        sync.Mutex
	suspended bool

	held bool

	wake   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}

	rebuild   atomic.Bool
	scheduled atomic.Bool
	onPanic   atomic.Pointer[func(PlanePanic)]
	backoff   time.Duration
	lastPanic time.Time
}

func (l *planeLife) begin(ctx context.Context) (context.Context, func(), <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.wake == nil {
		l.wake = make(chan struct{})
	}
	if l.suspended {
		return nil, nil, l.wake
	}
	loop, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	l.cancel, l.done = cancel, done
	return loop, func() {
		cancel()
		l.mu.Lock()
		if l.done == done {
			l.cancel, l.done = nil, nil
		}
		l.mu.Unlock()
		close(done)
	}, nil
}

func (r *RunConnector) serve(ctx context.Context, conn *nats.Conn) {
	for ctx.Err() == nil && !conn.IsClosed() {
		loop, end, wake := r.life.begin(ctx)
		if loop == nil {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-time.After(5 * time.Second):
			}
			continue
		}
		stopped := false
		func() {
			defer end()
			defer r.contain("serve")
			r.serveLoop(loop, conn)

			stopped = loop.Err() != nil && ctx.Err() == nil
		}()
		if !stopped && ctx.Err() == nil && !conn.IsClosed() {

			select {
			case <-ctx.Done():
				return
			case <-time.After(runRebuildMinBackoff):
			}
		}
	}
}

func (r *RunConnector) stopLoop(ctx context.Context) {
	r.life.mu.Lock()
	r.life.suspended = true
	cancel, done := r.life.cancel, r.life.done
	r.life.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(runStopWait):
		log.Printf("run plane: the serve loop did not stop within %s", runStopWait)
	}
}

func (r *RunConnector) wakeLoop() {
	r.life.mu.Lock()
	defer r.life.mu.Unlock()
	r.life.suspended = false
	if r.life.wake != nil {
		close(r.life.wake)
	}
	r.life.wake = make(chan struct{})
}

func (r *RunConnector) Suspended() bool {
	r.life.mu.Lock()
	defer r.life.mu.Unlock()
	return r.life.suspended
}

func (r *RunConnector) Suspend(ctx context.Context) {
	r.life.ops.Lock()
	defer r.life.ops.Unlock()
	r.stopLoop(ctx)
	r.life.mu.Lock()
	r.life.held = true
	r.life.mu.Unlock()
	if !r.life.rebuild.Load() {
		r.persist()
	}
}

func (r *RunConnector) Resume(ctx context.Context) error {
	r.life.ops.Lock()
	defer r.life.ops.Unlock()
	if !r.Suspended() {
		return nil
	}
	r.life.mu.Lock()
	r.life.held = false
	r.life.mu.Unlock()
	err := r.reload()
	r.wakeLoop()
	return err
}

func (r *RunConnector) Rebuild(ctx context.Context) error {
	r.life.ops.Lock()
	defer r.life.ops.Unlock()
	r.stopLoop(ctx)
	if !r.life.rebuild.Load() {

		r.persist()
	}
	err := r.reload()
	r.life.mu.Lock()
	held := r.life.held
	r.life.mu.Unlock()
	if !held {
		r.wakeLoop()
	}
	return err
}

func (r *RunConnector) reload() error {
	store := r.store
	if !r.writesAhead() {
		r.life.rebuild.Store(false)
		return nil
	}
	state, err := store.load()
	if err != nil {

		return err
	}
	r.mu.Lock()
	r.resetLocked()
	r.restoreLocked(state)
	r.mu.Unlock()
	r.adoptRecords()
	r.life.rebuild.Store(false)
	return nil
}

func (r *RunConnector) resetLocked() {
	r.seats = map[string]*runSeat{}
	r.outbox = map[string][]*runEntry{}
	r.exchange = map[string]*runExchange{}
	r.readDirect = map[string]map[string]bool{}
	r.relayRoutes = map[string]map[[2]string]*relayRoute{}
	r.serveLinks = map[string]*serveLink{}
	r.serveRelayFailed = map[string]map[string]time.Time{}
	r.sessions = map[string]*exchangeSession{}
	r.workspaces = map[string]*runWorkspaceLeg{}
	r.produced = map[string][]workspaceProduced{}
	r.deliveries = map[string][]workspaceDelivery{}
	r.epochs = map[string]int64{}
	r.reports = map[string]*runReportBatch{}
	r.laneKeys = map[string]map[string]ed25519.PublicKey{}
	r.receiptBatches = map[string]*runReceiptBatch{}
	r.relays = map[string]*runRelay{}
	r.capacity = newCapacityModel()
	r.rejections = nil
}

func (r *RunConnector) scheduleRebuild() {
	if !r.life.scheduled.CompareAndSwap(false, true) {
		return
	}
	r.life.mu.Lock()
	now := time.Now()
	switch {
	case r.life.backoff == 0 || now.Sub(r.life.lastPanic) > time.Minute:
		r.life.backoff = runRebuildMinBackoff
	default:
		r.life.backoff = min(2*r.life.backoff, runRebuildMaxBackoff)
	}
	r.life.lastPanic = now
	wait := r.life.backoff
	r.life.mu.Unlock()
	go func() {
		defer func() {

			r.life.scheduled.Store(false)
			if r.NeedsRebuild() {
				r.scheduleRebuild()
			}
		}()
		defer r.contain("rebuild")
		time.Sleep(wait)
		if !r.NeedsRebuild() {
			return
		}
		if err := r.Rebuild(context.Background()); err != nil {
			log.Printf("rebuild the run plane: %v", err)
			return
		}
		log.Printf("run plane rebuilt after a panic")
	}()
}

var errSuspended = errors.New("the run plane is suspended")
