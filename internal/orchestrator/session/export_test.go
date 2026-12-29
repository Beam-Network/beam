package session

import (
	"context"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/session/sessiontest"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func BindForTest(ctx context.Context, control *Control) (close func(), err error) {
	session, err := control.bind(ctx)
	if err != nil {
		return nil, err
	}
	return session.close, nil
}

func RouteFamilyForTest(control *Control, messageType string, encoded []byte) (ControlFamily, bool) {
	route := control.routes.route(messageType, func() domain.Kind { return msgpackKind(encoded) }, false)
	if route == nil {
		return "", false
	}
	return route.Family, true
}

func ShortenRetriesForTest(t *testing.T) {
	shortenControlRetryTimings(t)
	shortenSessionRetry(t, time.Millisecond, 4*time.Millisecond)
}

type FakeTransport = fakeBeamCoreTransport

func NewFakeTransport(conn *sessiontest.FakeConn) *FakeTransport {
	return &fakeBeamCoreTransport{conn: conn}
}

func (transport *fakeBeamCoreTransport) Connection() *sessiontest.FakeConn { return transport.conn }

func (s *BeamCoreConnector) SetDialForTest(dial func() (*FakeTransport, error)) {
	s.dial = func(context.Context, NATSConfig) (beamCoreTransport, error) {
		transport, err := dial()
		if err != nil {
			return nil, err
		}
		return transport, nil
	}
}

func (s *BeamCoreConnector) HandleJetStreamForTest(ctx context.Context, encoded []byte) error {
	return s.handle(ctx, encoded)
}
