package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var errBeamCoreControlNotConfigured = errors.New("BeamCore orchestrator control is not configured")

func (s *BeamCoreConnector) Run(ctx context.Context) error {
	if !s.running.CompareAndSwap(false, true) {
		return errors.New("BeamCore control session is already running")
	}
	defer s.running.Store(false)
	if err := checkNATSConfig(s.config); err != nil {
		return fmt.Errorf("%s: %w", s.config.Name, err)
	}
	if !s.controlConfigured() && s.config.TaskSubject == "" {
		return errBeamCoreControlNotConfigured
	}

	for _, plane := range s.planes {
		if starter, ok := plane.(Starter); ok {
			stop := starter.Start()
			defer stop()
		}
	}
	runSessions(ctx, s.health, s.runSession)
	return nil
}

func (s *BeamCoreConnector) Session() SessionStatus { return s.health.snapshot() }

func (s *BeamCoreConnector) controlConfigured() bool {
	return strings.TrimSpace(s.config.Hotkey) != "" && s.config.GatewayURL != ""
}

func (s *BeamCoreConnector) runSession(ctx context.Context, opened func()) error {
	transport, err := s.dial(ctx, s.config)
	if err != nil {
		return err
	}
	defer transport.close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	control := NewControl(s.config, transport.controlConnection(), s.planes...)
	control.families = s.families
	control.onPanic = s.reportPanic
	var controlSession *controlSession
	if control.Enabled() {
		if controlSession, err = control.bind(ctx); err != nil {
			return err
		}
		defer controlSession.close()
		opened()
	}

	s.control.Store(control)
	defer s.control.Store(nil)

	for _, plane := range s.planes {
		stop := plane.Open(ctx, control)
		defer stop()
	}
	if controlSession != nil {
		if s.config.TaskSubject == "" {
			return controlSession.run(ctx)
		}
		results := make(chan error, 2)
		go func() { results <- controlSession.run(ctx) }()
		go func() { results <- transport.consume(ctx, s.handle, nil) }()
		err := <-results
		cancel()
		<-results
		return err
	}
	return transport.consume(ctx, s.handle, opened)
}

func (s *BeamCoreConnector) AttachFamily(family ControlFamily) error {
	return s.setFamily(family, true)
}

func (s *BeamCoreConnector) DetachFamily(family ControlFamily) error {
	return s.setFamily(family, false)
}

func (s *BeamCoreConnector) setFamily(family ControlFamily, attached bool) error {
	configured, err := s.familyConfigured(family)
	if err != nil {
		return err
	}
	if !configured {
		return fmt.Errorf("the %s family is not configured on this orchestrator", family)
	}
	s.families.set(family, attached)
	return nil
}

func (s *BeamCoreConnector) Families() []ControlFamilyStatus {
	statuses := make([]ControlFamilyStatus, 0, len(ControlFamilies()))
	for _, family := range ControlFamilies() {
		configured, _ := s.familyConfigured(family)
		statuses = append(statuses, ControlFamilyStatus{Family: family, Configured: configured,
			Attached: configured && s.families.attached(family)})
	}
	return statuses
}

func (s *BeamCoreConnector) familyConfigured(family ControlFamily) (bool, error) {
	if err := checkFamily(family); err != nil {
		return false, err
	}
	return s.controlConfigured() && s.routes.configured(family), nil
}
