package session

import (
	"context"
	"time"

	"github.com/nats-io/nats.go"
)

type NATSConnection struct{ connector *natsConnector }

func ConnectNATS(config NATSConfig) (*NATSConnection, error) {
	connector, err := connectNATS(config)
	if err != nil {
		return nil, err
	}
	return &NATSConnection{connector: connector}, nil
}

func CheckNATSConfig(config NATSConfig) error { return checkNATSConfig(config) }

func (c *NATSConnection) Conn() *nats.Conn { return c.connector.conn }

func (c *NATSConnection) Consume(ctx context.Context, handle func(context.Context, []byte) error, ready func()) error {
	return c.connector.consume(ctx, handle, ready)
}

func (c *NATSConnection) Request(ctx context.Context, subject string, value []byte) ([]byte, error) {
	return c.connector.request(ctx, subject, value)
}

func (c *NATSConnection) Close() { c.connector.close() }

func Acknowledged(ctx context.Context, connection *NATSConnection, subject string, payload []byte, authority string) error {
	return acknowledged(ctx, connection.connector, subject, payload, authority)
}

type SessionHealth struct{ health *sessionHealth }

func NewSessionHealth(name string) *SessionHealth {
	return &SessionHealth{health: newSessionHealth(name)}
}

func (h *SessionHealth) Snapshot() SessionStatus { return h.health.snapshot() }

func RunSessions(ctx context.Context, health *SessionHealth, open func(ctx context.Context, opened func()) error) {
	runSessions(ctx, health.health, open)
}

func Fallback(value, other string) string { return fallback(value, other) }

func SetSessionRetryBackoff(minimum, maximum time.Duration) (restore func()) {
	previousMin, previousMax, previousStable := sessionRetryMinBackoff, sessionRetryMaxBackoff, sessionStableAfter
	sessionRetryMinBackoff, sessionRetryMaxBackoff, sessionStableAfter = minimum, maximum, time.Hour
	return func() {
		sessionRetryMinBackoff, sessionRetryMaxBackoff, sessionStableAfter = previousMin, previousMax, previousStable
	}
}
