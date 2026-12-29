package planeapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	workloadcheckpoint "github.com/Beam-Network/beam/internal/workload/checkpoint"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/delivery"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const (
	cancelGrace = 30 * time.Second

	verdictWait = 30 * time.Second

	maxQueuedProgress = 1024
)

type SessionHooks struct {
	Media func(session *Session, message wcp.MediaControl)

	Capacity func(session *Session, capacity *mediacontracts.WorkerCapacity)

	Relay func(session *Session, message RelayMessage)
}

type Session struct {
	conn  *Conn
	plane string
	hooks SessionHooks

	next      atomic.Uint64
	lastFrame atomic.Int64

	mu         sync.Mutex
	executions map[string]*execution
	calls      map[string]chan Frame
	failure    string

	failedServing bool
	err           error

	ready     chan struct{}
	readyOnce sync.Once

	verdict     chan struct{}
	verdictOnce sync.Once
	crashed     string
	closing     chan struct{}
	closeOnce   sync.Once
	done        chan struct{}
}

type execution struct {
	mu       sync.Mutex
	events   []Event
	progress int
	signal   chan struct{}
}

func (e *execution) push(event Event) {
	e.mu.Lock()
	if event.Type == EventProgress {
		if e.progress >= maxQueuedProgress {
			e.mu.Unlock()
			return
		}
		e.progress++
	}
	e.events = append(e.events, event)
	e.mu.Unlock()
	select {
	case e.signal <- struct{}{}:
	default:
	}
}

func (e *execution) pop() (Event, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) == 0 {
		return Event{}, false
	}
	event := e.events[0]
	e.events = e.events[1:]
	if event.Type == EventProgress {
		e.progress--
	}
	return event, true
}

func NewSession(conn *Conn, plane string, hooks SessionHooks) *Session {
	s := &Session{conn: conn, plane: plane, hooks: hooks, executions: map[string]*execution{},
		calls: map[string]chan Frame{}, ready: make(chan struct{}), verdict: make(chan struct{}),
		closing: make(chan struct{}), done: make(chan struct{})}
	s.lastFrame.Store(time.Now().UnixNano())
	return s
}

func (s *Session) Plane() string { return s.plane }

func (s *Session) Ready() <-chan struct{} { return s.ready }

func (s *Session) Done() <-chan struct{} { return s.done }

func (s *Session) Closing() <-chan struct{} { return s.closing }

func (s *Session) LastFrame() time.Time { return time.Unix(0, s.lastFrame.Load()) }

func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != "" {
		return goneError(fmt.Sprintf("%s plane failed: %s", s.plane, s.failure))
	}
	if s.err != nil && !errors.Is(s.err, ErrPlaneGone) {
		return fmt.Errorf("%w: %v", ErrPlaneGone, s.err)
	}
	return ErrPlaneGone
}

type goneError string

func (e goneError) Error() string        { return string(e) }
func (e goneError) Is(target error) bool { return target == ErrPlaneGone }

func (s *Session) Configure(config any) error {
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return s.conn.Send(Frame{Type: FrameConfigure, Config: encoded})
}

func (s *Session) Grant(n int) error {
	if n <= 0 {
		return nil
	}
	return s.conn.Post(Frame{Type: FrameCredit, Credit: n})
}

const ExecutionLabel = "beam_execution"

func (s *Session) Conclude(crashed string) {
	s.verdictOnce.Do(func() {
		s.mu.Lock()
		s.crashed = crashed
		s.mu.Unlock()
		close(s.verdict)
	})
}

type LostError struct {
	Err error

	Crashed, Attributed bool
}

func (e *LostError) Error() string {
	if e.Crashed {
		return "this execution crashed the plane: " + e.Err.Error()
	}
	return e.Err.Error()
}
func (e *LostError) Unwrap() error { return e.Err }

func (s *Session) lost(ctx context.Context, id string, err error) error {
	timer := time.NewTimer(verdictWait)
	defer timer.Stop()
	select {
	case <-s.verdict:
	case <-timer.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	crashed, failedServing := s.crashed, s.failedServing
	s.mu.Unlock()
	if !errors.Is(err, ErrPlaneGone) {
		err = fmt.Errorf("%w: %v", ErrPlaneGone, err)
	}

	return &LostError{Err: err, Crashed: crashed != "" && crashed == id, Attributed: crashed != "" || failedServing}
}

func (s *Session) Relay(message RelayMessage) error {
	return s.conn.Post(Frame{Type: FrameRelay, Relay: &message})
}

func (s *Session) Drain() error { return s.conn.Send(Frame{Type: FrameDrain}) }

func (s *Session) Close() error {
	s.closeOnce.Do(func() { close(s.closing) })
	return s.conn.Close()
}

func (s *Session) Run() {
	err := s.read()
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	_ = s.Close()
	close(s.done)
}

func (s *Session) read() error {
	for {
		frame, err := s.conn.Receive()
		if err != nil {
			return err
		}
		s.lastFrame.Store(time.Now().UnixNano())
		switch frame.Type {
		case FrameReady:
			s.readyOnce.Do(func() { close(s.ready) })
		case FrameFailed:
			s.mu.Lock()
			s.failure = frame.Error
			select {
			case <-s.ready:
				s.failedServing = true
			default:
			}
			s.mu.Unlock()
		case FrameReply:
			s.mu.Lock()
			reply := s.calls[frame.ID]
			delete(s.calls, frame.ID)
			s.mu.Unlock()
			if reply != nil {
				reply <- frame
			}
		case FrameEvent:
			if frame.Event == nil {
				return errors.New("plane event frame without an event")
			}
			s.mu.Lock()
			running := s.executions[frame.ID]
			s.mu.Unlock()
			if running != nil {
				running.push(*frame.Event)
			}
		case FrameMedia:
			if frame.Media == nil {
				return errors.New("plane media frame without a message")
			}
			if s.hooks.Media != nil {
				s.hooks.Media(s, *frame.Media)
			}
		case FrameRelay:
			if frame.Relay == nil {
				return errors.New("plane relay frame without a message")
			}
			if s.hooks.Relay != nil {
				s.hooks.Relay(s, *frame.Relay)
			}
		case FramePing:
		case FrameCapacity:
			if s.hooks.Capacity != nil {
				s.hooks.Capacity(s, frame.Capacity)
			}
		default:
			return fmt.Errorf("unexpected plane frame %q", frame.Type)
		}
	}
}

func (s *Session) newID() string { return strconv.FormatUint(s.next.Add(1), 10) }

func (s *Session) call(ctx context.Context, frame Frame) (Frame, error) {
	frame.ID = s.newID()
	reply := make(chan Frame, 1)
	s.mu.Lock()
	s.calls[frame.ID] = reply
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.calls, frame.ID)
		s.mu.Unlock()
	}()
	deadline, _ := ctx.Deadline()
	if err := s.conn.SendBy(deadline, frame); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return Frame{}, context.DeadlineExceeded
		}
		return Frame{}, err
	}
	select {
	case answer := <-reply:
		return answer, nil
	case <-s.done:
		return Frame{}, s.Err()
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	}
}

func (s *Session) Validate(ctx context.Context, spec domain.Spec) error {
	answer, err := s.call(ctx, Frame{Type: FrameValidate, Request: &Request{Spec: spec}})
	if err != nil {
		return err
	}
	if answer.Error != "" {
		return errors.New(answer.Error)
	}
	return nil
}

func (s *Session) Extend(ctx context.Context, spec domain.Spec, extension domain.Extension) (domain.Spec, error) {
	answer, err := s.call(ctx, Frame{Type: FrameExtend, Request: &Request{Spec: spec}, Extension: &extension})
	if err != nil {
		return domain.Spec{}, err
	}
	switch {
	case answer.Error == runtime.ErrLeaseExtensionUnsupported.Error():
		return domain.Spec{}, runtime.ErrLeaseExtensionUnsupported
	case answer.Error != "":
		return domain.Spec{}, errors.New(answer.Error)
	case answer.Extended == nil:
		return domain.Spec{}, errors.New("the plane's extend reply carries no spec")
	}
	return *answer.Extended, nil
}

func (s *Session) DeliverMedia(ctx context.Context, message wcp.MediaControl) error {
	answer, err := s.call(ctx, Frame{Type: FrameMedia, Media: &message})
	if err != nil {
		return err
	}
	if answer.Error != "" {
		return errors.New(answer.Error)
	}
	return nil
}

func (s *Session) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	id := s.newID()
	running := &execution{signal: make(chan struct{}, 1)}
	s.mu.Lock()
	s.executions[id] = running
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.executions, id)
		s.mu.Unlock()
	}()
	request := Request{Spec: spec, Checkpoint: workloadcheckpoint.Snapshot(ctx), Resumed: delivery.Resumed(ctx)}
	if err := s.conn.Send(Frame{Type: FrameExecute, ID: id, Request: &request}); err != nil {
		return domain.Result{}, s.lost(ctx, id, err)
	}
	collector := Collector{Source: s.plane + " plane"}
	cancel := func() { _ = s.conn.Post(Frame{Type: FrameCancel, ID: id}) }

	drain := func() (bool, error) {
		for {
			event, ok := running.pop()
			if !ok {
				return false, nil
			}
			if err := collector.Apply(ctx, event); err != nil {
				cancel()
				return true, err
			}
			if collector.Done() {
				return true, nil
			}
		}
	}
	cancelled := ctx.Done()
	var grace <-chan time.Time
	for {
		select {
		case <-running.signal:
			if done, err := drain(); err != nil {
				return domain.Result{}, err
			} else if done {
				return outcome(&collector)
			}
		case <-s.done:

			if done, err := drain(); err != nil {
				return domain.Result{}, err
			} else if done {
				return outcome(&collector)
			}
			return domain.Result{}, s.lost(ctx, id, s.Err())
		case <-cancelled:
			cancelled = nil
			cancel()
			timer := time.NewTimer(cancelGrace)
			defer timer.Stop()
			grace = timer.C
		case <-grace:
			return domain.Result{}, ctx.Err()
		}
	}
}

func outcome(collector *Collector) (domain.Result, error) {
	result, err := collector.Outcome()
	if result == nil {
		if err == nil {
			err = errors.New("plane execution ended without a result")
		}
		return domain.Result{}, err
	}
	return *result, err
}
