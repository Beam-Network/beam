package planeapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/wcp"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/runtime"
)

const DefaultCapacityInterval = 2 * time.Second

const DefaultPingInterval = time.Second

const DefaultCapacityStall = 30 * time.Second

var ErrCapacityStalled = errors.New("the media capacity was not measured in time: the media fleet is stuck")

type Plane struct {
	Handler  runtime.Handler
	Handlers []runtime.Handler

	Media wcp.MediaBinder

	Relay func(message RelayMessage, send func(RelayMessage) error)

	CapacityInterval time.Duration
	PingInterval     time.Duration

	CapacityStall time.Duration

	Logf func(format string, args ...any)
}

func ReceiveConfig(conn *Conn, plane string, config any) error {
	frame, err := conn.Receive()
	if err != nil {
		return fmt.Errorf("%s plane: read the configuration: %w", plane, err)
	}
	if frame.Type != FrameConfigure {
		return fmt.Errorf("%s plane: the node sent %q before its configuration", plane, frame.Type)
	}
	if err := json.Unmarshal(frame.Config, config); err != nil {
		return fmt.Errorf("%s plane: configuration: %w", plane, err)
	}
	return nil
}

func Fail(conn *Conn, err error) error {
	_ = conn.Send(Frame{Type: FrameFailed, Error: err.Error()})
	return err
}

func Serve(ctx context.Context, conn *Conn, plane Plane) error {
	handlers := map[domain.Kind]runtime.Handler{}
	for _, handler := range append([]runtime.Handler{plane.Handler}, plane.Handlers...) {
		if handler == nil {
			continue
		}
		if _, ok := handlers[handler.Kind()]; ok {
			return fmt.Errorf("a plane has two %s handlers", handler.Kind())
		}
		handlers[handler.Kind()] = handler
	}
	if len(handlers) == 0 && plane.Relay == nil {
		return errors.New("a plane needs a handler")
	}
	if plane.CapacityInterval <= 0 {
		plane.CapacityInterval = DefaultCapacityInterval
	}
	if plane.PingInterval <= 0 {
		plane.PingInterval = DefaultPingInterval
	}
	if plane.CapacityStall == 0 {
		plane.CapacityStall = DefaultCapacityStall
	}
	if plane.Logf == nil {
		plane.Logf = log.Printf
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &planeServer{conn: conn, plane: plane, handlers: handlers, ctx: ctx, executions: map[string]context.CancelFunc{},
		terminals: make(chan terminal), credits: make(chan int, 16), drained: make(chan struct{}), stalled: make(chan struct{}), started: time.Now()}
	s.refreshCapacity()
	if err := conn.Send(s.capacityFrame()); err != nil {
		return err
	}
	go s.write()
	go s.ping()
	go s.measure()
	if err := conn.Send(Frame{Type: FrameReady}); err != nil {
		return err
	}
	readErr := make(chan error, 1)
	go func() { readErr <- s.read() }()
	var err error
	select {
	case err = <-readErr:
	case <-s.drained:
	case <-s.stalled:

		err = ErrCapacityStalled
		_ = conn.Send(Frame{Type: FrameFailed, Error: err.Error()})
		_ = conn.Close()
	case <-ctx.Done():
		err = ctx.Err()
	}

	cancel()
	s.waitExecutions(executionStopTimeout)
	return err
}

const executionStopTimeout = 10 * time.Second

func (s *planeServer) waitExecutions(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		s.plane.Logf("plane: executions still running %s after the stop", timeout)
	}
}

type planeServer struct {
	conn     *Conn
	plane    Plane
	handlers map[domain.Kind]runtime.Handler
	ctx      context.Context

	mu         sync.Mutex
	executions map[string]context.CancelFunc
	draining   bool
	drained    chan struct{}
	drainOnce  sync.Once
	running    sync.WaitGroup

	terminals chan terminal
	credits   chan int

	capacity atomic.Pointer[capacityValue]
	started  time.Time
	measured atomic.Int64

	stalled chan struct{}
}

type capacityValue struct {
	value *mediacontracts.WorkerCapacity
}

func (s *planeServer) refreshCapacity() {
	value := &capacityValue{}
	if s.plane.Media != nil {
		value.value = s.plane.Media.Capacity()
	}
	s.capacity.Store(value)
	s.measured.Store(int64(time.Since(s.started)))
}

func (s *planeServer) measure() {
	ticker := time.NewTicker(s.plane.CapacityInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.refreshCapacity()
		}
	}
}

func (s *planeServer) ping() {
	ticker := time.NewTicker(s.plane.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if s.capacityStalled() {
				s.plane.Logf("plane: the media capacity was not measured for %s: the media fleet is stuck, the plane stops", s.plane.CapacityStall)
				close(s.stalled)
				return
			}
			_ = s.conn.SendBy(time.Now().Add(s.plane.PingInterval), Frame{Type: FramePing})
		}
	}
}

func (s *planeServer) capacityStalled() bool {
	if s.plane.Media == nil || s.plane.CapacityStall < 0 {
		return false
	}
	return time.Since(s.started)-time.Duration(s.measured.Load()) > s.plane.CapacityStall
}

type terminal struct {
	frame Frame
	sent  chan error

	before int
}

func (s *planeServer) capacityFrame() Frame {
	frame := Frame{Type: FrameCapacity}
	if measured := s.capacity.Load(); measured != nil {
		frame.Capacity = measured.value
	}
	return frame
}

func (s *planeServer) write() {
	var source <-chan wcp.MediaControl
	if s.plane.Media != nil {
		source = s.plane.Media.Outbound()
	}
	ticker := time.NewTicker(s.plane.CapacityInterval)
	defer ticker.Stop()
	credits := 0
	var pending []terminal
	flush := func() {
		for len(pending) > 0 && pending[0].before <= 0 {
			pending[0].sent <- s.conn.Send(pending[0].frame)
			pending = pending[1:]
		}
	}
	for {
		outbound := source
		if credits <= 0 {
			outbound = nil
		}
		select {
		case <-s.ctx.Done():
			for _, waiting := range pending {
				waiting.sent <- s.ctx.Err()
			}
			return
		case granted := <-s.credits:
			credits += granted
		case message := <-outbound:
			credits--
			_ = s.conn.Send(Frame{Type: FrameMedia, Media: &message})
			for index := range pending {
				pending[index].before--
			}
			flush()
		case <-ticker.C:
			_ = s.conn.Send(s.capacityFrame())
		case last := <-s.terminals:
			last.before = len(source)
			pending = append(pending, last)
			flush()
		}
	}
}

func (s *planeServer) read() error {
	for {
		frame, err := s.conn.Receive()
		if err != nil {
			return err
		}
		switch frame.Type {
		case FrameExecute:
			if frame.Request == nil || frame.ID == "" {
				return errors.New("execute frame without a request")
			}
			s.execute(frame.ID, *frame.Request)
		case FrameCredit:
			if frame.Credit > 0 {
				select {
				case s.credits <- frame.Credit:
				case <-s.ctx.Done():
					return s.ctx.Err()
				}
			}
		case FrameCancel:
			s.mu.Lock()
			cancel := s.executions[frame.ID]
			s.mu.Unlock()
			if cancel != nil {
				cancel()
			}
		case FrameValidate:
			reply := Frame{Type: FrameReply, ID: frame.ID}
			if frame.Request == nil {
				reply.Error = "validate frame without a request"
			} else if handler, err := s.handler(frame.Request.Spec.Kind); err != nil {
				reply.Error = err.Error()
			} else if err := handler.Validate(frame.Request.Spec); err != nil {
				reply.Error = err.Error()
			}
			if err := s.conn.Send(reply); err != nil {
				return err
			}
		case FrameExtend:
			reply := Frame{Type: FrameReply, ID: frame.ID}
			if extended, err := s.extend(frame); err != nil {
				reply.Error = err.Error()
			} else {
				reply.Extended = &extended
			}
			if err := s.conn.Send(reply); err != nil {
				return err
			}
		case FrameMedia:
			reply := Frame{Type: FrameReply, ID: frame.ID}
			switch {
			case frame.Media == nil:
				reply.Error = "media frame without a message"
			case s.plane.Media == nil:
				reply.Error = "this plane holds no media role"
			default:
				if err := s.plane.Media.Deliver(*frame.Media); err != nil {
					reply.Error = err.Error()
				}
			}
			if err := s.conn.Send(reply); err != nil {
				return err
			}
		case FrameRelay:
			if frame.Relay == nil {
				return errors.New("relay frame without a message")
			}
			if s.plane.Relay != nil {
				s.plane.Relay(*frame.Relay, s.sendRelay)
			}
		case FrameDrain:
			s.mu.Lock()
			s.draining = true
			idle := len(s.executions) == 0
			s.mu.Unlock()
			if idle {
				s.plane.Logf("plane drained: nothing runs")
				s.drainOnce.Do(func() { close(s.drained) })
			} else {
				s.plane.Logf("plane draining: no new work, finishing what runs")
			}
		default:
			return errors.New("unexpected node frame " + frame.Type)
		}
	}
}

func (s *planeServer) execute(id string, request Request) {
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		_ = s.send(id, Event{Type: EventError, Error: "the plane is draining"})
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.executions[id] = cancel
	s.running.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.running.Done()
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.executions, id)
			idle := s.draining && len(s.executions) == 0
			s.mu.Unlock()
			if idle {
				s.drainOnce.Do(func() { close(s.drained) })
			}
		}()

		pprof.Do(ctx, pprof.Labels(ExecutionLabel, id), func(ctx context.Context) {
			defer func() {
				if recovered := recover(); recovered != nil {
					s.plane.Logf("plane: execution %s of %s panicked: %v\n%s", id, request.Spec.Key(), recovered, debug.Stack())
					_ = s.send(id, Event{Type: EventError, Error: fmt.Sprintf("the workload panicked in its plane: %v", recovered)})
				}
			}()
			emit := func(event Event) error { return s.send(id, event) }
			handler, err := s.handler(request.Spec.Kind)
			if err != nil {
				_ = emit(Event{Type: EventError, Error: err.Error()})
				return
			}
			_ = Execute(ctx, handler, request, emit)
		})
	}()
}

func (s *planeServer) extend(frame Frame) (domain.Spec, error) {
	if frame.Request == nil || frame.Extension == nil {
		return domain.Spec{}, errors.New("extend frame without a spec or an extension")
	}
	handler, err := s.handler(frame.Request.Spec.Kind)
	if err != nil {
		return domain.Spec{}, err
	}
	extender, ok := handler.(runtime.LeaseExtender)
	if !ok {
		return domain.Spec{}, runtime.ErrLeaseExtensionUnsupported
	}
	return extender.ExtendLease(frame.Request.Spec, *frame.Extension)
}

func (s *planeServer) sendRelay(message RelayMessage) error {
	return s.conn.Send(Frame{Type: FrameRelay, Relay: &message})
}

func (s *planeServer) handler(kind domain.Kind) (runtime.Handler, error) {
	if handler, ok := s.handlers[kind]; ok {
		return handler, nil
	}
	return nil, fmt.Errorf("this plane does not run %s", kind)
}

func (s *planeServer) send(id string, event Event) error {
	frame := Frame{Type: FrameEvent, ID: id, Event: &event}
	if !event.Terminal() {
		return s.conn.Send(frame)
	}
	sent := make(chan error, 1)
	select {
	case s.terminals <- terminal{frame: frame, sent: sent}:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	select {
	case err := <-sent:
		return err
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}
