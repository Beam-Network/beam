package session

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
)

type PlanePanic struct {
	Plane       Plane
	MessageType string
	Value       any
	Stack       []byte
}

func (p *PlanePanic) Error() string {
	return fmt.Sprintf("BeamCore %s: plane panicked: %v", p.MessageType, p.Value)
}

func (s *BeamCoreConnector) OnPlanePanic(handler func(*PlanePanic)) {
	if handler == nil {
		s.onPanic.Store(nil)
		return
	}
	s.onPanic.Store(&handler)
}

func (s *BeamCoreConnector) reportPanic(panicked *PlanePanic) {
	if handler := s.onPanic.Load(); handler != nil {
		(*handler)(panicked)
	}
}

func handleRecovered(ctx context.Context, plane Plane, messageType string, payload []byte,
	report func(*PlanePanic)) (err error) {
	defer func() {
		if value := recover(); value != nil {
			panicked := &PlanePanic{Plane: plane, MessageType: messageType, Value: value, Stack: debug.Stack()}
			log.Printf("ERROR BeamCore %s: recovered panic of its plane: %v\n%s", messageType, value, panicked.Stack)
			if report != nil {
				report(panicked)
			}
			err = panicked
		}
	}()
	return plane.Handle(ctx, messageType, payload)
}

func (control *Control) RecoverPanic(plane Plane, messageType string) {
	value := recover()
	if value == nil {
		return
	}
	panicked := &PlanePanic{Plane: plane, MessageType: messageType, Value: value, Stack: debug.Stack()}
	log.Printf("ERROR BeamCore %s: recovered panic of its plane: %v\n%s", messageType, value, panicked.Stack)
	if control != nil && control.onPanic != nil {
		control.onPanic(panicked)
	}
}
