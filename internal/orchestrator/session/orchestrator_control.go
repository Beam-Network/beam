package session

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const DefaultControlPrefix = "beam.orch.control.v2"

var (
	controlHeartbeatInterval     = 15 * time.Second
	controlHeartbeatFailureLimit = 4
	controlRetryInitialBackoff   = time.Second
	controlRetryMaxBackoff       = 15 * time.Second
)

type Control struct {
	config NATSConfig
	conn   ControlConn

	routes *controlRoutes

	families                  *controlFamilies
	lastCapabilityFingerprint string

	onPanic func(*PlanePanic)
}

type ControlConn interface {
	ChanSubscribe(subject string, messages chan *nats.Msg) (unsubscribe func() error, err error)
	FlushWithContext(ctx context.Context) error
	RequestWithContext(ctx context.Context, subject string, payload []byte) (*nats.Msg, error)
	Publish(subject string, payload []byte) error
}

type natsControlConnection struct {
	conn *nats.Conn
}

func (connection natsControlConnection) ChanSubscribe(subject string, messages chan *nats.Msg) (func() error, error) {
	subscription, err := connection.conn.ChanSubscribe(subject, messages)
	if err != nil {
		return nil, err
	}
	return subscription.Unsubscribe, nil
}

func (connection natsControlConnection) FlushWithContext(ctx context.Context) error {
	return connection.conn.FlushWithContext(ctx)
}

func (connection natsControlConnection) RequestWithContext(ctx context.Context, subject string, payload []byte) (*nats.Msg, error) {
	return connection.conn.RequestWithContext(ctx, subject, payload)
}

func (connection natsControlConnection) Publish(subject string, payload []byte) error {
	return connection.conn.Publish(subject, payload)
}

type controlSession struct {
	control       *Control
	router        *controlRouter
	queue         *roomWorkloadQueue
	messages      chan *nats.Msg
	relayMessages chan *nats.Msg
	unsubscribe   []func() error
}

func NewControl(config NATSConfig, conn ControlConn, planes ...Plane) *Control {
	if config.Environment == "" {
		config.Environment = "dev"
	}
	if config.ControlPrefix == "" {
		config.ControlPrefix = DefaultControlPrefix
	}
	if config.RequestTimeout <= 0 {
		config.RequestTimeout = 10 * time.Second
	}
	config.Hotkey = strings.TrimSpace(config.Hotkey)
	return &Control{config: config, conn: conn, routes: newControlRoutes(planes)}
}

func (control *Control) Enabled() bool {
	return control != nil && control.conn != nil && control.config.Hotkey != "" && control.config.GatewayURL != ""
}

func (control *Control) Hotkey() string { return control.config.Hotkey }

func (control *Control) bind(ctx context.Context) (_ *controlSession, err error) {
	if !control.Enabled() {
		return &controlSession{control: control}, nil
	}
	if err := retryTransientControl(ctx, "register Orchestrator", func() error {
		return control.Request(ctx, "register", map[string]any{"gateway_url": control.config.GatewayURL, "ready": true})
	}); err != nil {
		return nil, fmt.Errorf("register Orchestrator: %w", err)
	}
	if err := retryTransientControl(ctx, "publish Orchestrator capability", func() error {
		return control.publishCapability(ctx, true)
	}); err != nil {
		return nil, err
	}
	session := &controlSession{control: control, messages: make(chan *nats.Msg, 256), relayMessages: make(chan *nats.Msg, 256)}
	defer func() {
		if err != nil {
			session.close()
		}
	}()
	if control.routes.queued {
		session.queue = newRoomWorkloadQueue(control.processRoomWorkloadJob)
	}

	session.router = control.newRouter(session.queue)
	for _, messageType := range session.router.types {
		messages := session.messages
		if session.router.relayType(messageType) {
			messages = session.relayMessages
		}
		var unsubscribe func() error
		if unsubscribe, err = control.conn.ChanSubscribe(control.subject("runtime", messageType), messages); err != nil {
			return nil, err
		}
		session.unsubscribe = append(session.unsubscribe, unsubscribe)
	}
	flushCtx, cancelFlush := context.WithTimeout(ctx, control.config.RequestTimeout)
	defer cancelFlush()
	if err = control.conn.FlushWithContext(flushCtx); err != nil {
		return nil, err
	}
	return session, nil
}

func (session *controlSession) close() {
	for index := len(session.unsubscribe) - 1; index >= 0; index-- {
		_ = session.unsubscribe[index]()
	}
	session.unsubscribe = nil
}

func (session *controlSession) run(ctx context.Context) error {
	control := session.control
	if control == nil || !control.Enabled() {
		return nil
	}
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatErrors := make(chan error, 1)
	heartbeatStopped := make(chan struct{})
	go func() {
		control.runHeartbeat(heartbeatCtx, heartbeatErrors)
		close(heartbeatStopped)
	}()
	defer func() {
		stopHeartbeat()
		<-heartbeatStopped
	}()
	if session.router.hasRelays() {
		relayCtx, stopRelays := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			runRelayMessages(relayCtx, session.relayMessages, session.router.dispatch)
			close(stopped)
		}()
		defer func() {
			stopRelays()
			<-stopped
		}()
	}
	if session.queue != nil {
		jobsCtx, stopJobs := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			session.queue.run(jobsCtx)
			close(stopped)
		}()
		defer func() {
			stopJobs()
			<-stopped
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-heartbeatErrors:
			return err
		case message := <-session.messages:
			if message == nil {
				return nil
			}

			messageType := message.Subject[strings.LastIndex(message.Subject, ".")+1:]
			if err := session.router.dispatch(ctx, messageType, message.Data); err != nil {
				log.Printf("ignore invalid BeamCore %s: %v", messageType, err)
			}
		}
	}
}

func runRelayMessages(ctx context.Context, messages <-chan *nats.Msg, dispatch func(context.Context, string, []byte) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-messages:
			if message == nil {
				return
			}
			messageType := message.Subject[strings.LastIndex(message.Subject, ".")+1:]
			if err := dispatch(ctx, messageType, message.Data); err != nil {
				log.Printf("ignore invalid BeamCore %s: %v", messageType, err)
			}
		}
	}
}
