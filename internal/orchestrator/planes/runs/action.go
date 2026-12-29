package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/orchestrator/dispatch"
	"github.com/Beam-Network/beam/internal/orchestrator/registry"
	"github.com/Beam-Network/beam/internal/orchestrator/session"
	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
	"github.com/nats-io/nats.go"
)

var (
	actionHeartbeatInterval = 15 * time.Second
	actionWorkerMaxAge      = 30 * time.Second

	capabilityReportGap = time.Second

	actionResendInterval = 3 * time.Second
	actionAckDeadline    = 30 * time.Second

	legacyRetry = 10 * time.Minute
)

type ActionConnector struct {
	config   session.NATSConfig
	policy   ActionPolicy
	tasks    *dispatch.Service
	registry *registry.Registry

	mu      sync.Mutex
	conn    *nats.Conn
	waiters map[string]actionWaiter

	run *RunConnector

	changes chan struct{}

	legacyCapability bool
	legacyAt         time.Time

	headsOff   bool
	headsOffAt time.Time

	reachabilityOff   bool
	reachabilityOffAt time.Time

	reverseOff   bool
	reverseOffAt time.Time

	relayOff       bool
	relayOffAt     time.Time
	relaysAccepted atomic.Bool

	crossOff      bool
	crossOffAt    time.Time
	crossAccepted atomic.Bool

	spreadOff   bool
	spreadOffAt time.Time

	reservedOff   bool
	reservedOffAt time.Time

	grantOff   bool
	grantOffAt time.Time

	modelsGrantOff   bool
	modelsGrantOffAt time.Time

	reachabilityAccepted atomic.Bool

	sharedAccepted atomic.Bool

	acceptedLogged string
}

type actionWaiter struct {
	ackType string
	acks    chan any
}

func NewActionConnector(config session.NATSConfig, policy ActionPolicy, tasks *dispatch.Service,
	orchestratorRegistry *registry.Registry) (*ActionConnector, error) {
	if tasks == nil || orchestratorRegistry == nil {
		return nil, errors.New("action connector needs the orchestration service and the Worker registry")
	}
	if strings.TrimSpace(config.Hotkey) == "" {
		return nil, errors.New("action connector needs the orchestrator hotkey")
	}
	trim := func(values []string) []string {
		trimmed := []string{}
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" && !slices.Contains(trimmed, value) {
				trimmed = append(trimmed, value)
			}
		}
		return trimmed
	}
	policy.Runtimes, policy.TrustLevels = trim(policy.Runtimes), trim(policy.TrustLevels)
	if len(policy.Runtimes) == 0 || len(policy.TrustLevels) == 0 || policy.MaxConcurrentActions < 0 {
		return nil, errors.New("action policy needs runtimes and trust levels")
	}
	for _, runtime := range policy.Runtimes {
		if runtime != "oci" && runtime != "wasi" {
			return nil, fmt.Errorf("unsupported action runtime %q", runtime)
		}
	}
	for _, level := range policy.TrustLevels {
		if level != "builtin" && level != "verified" && level != "external" {
			return nil, fmt.Errorf("unknown action trust level %q", level)
		}
	}
	if config.Environment == "" {
		config.Environment = "dev"
	}

	config.Name = "beam-orchestrator-action"
	config.InboxPrefix = ""
	config.Stream, config.TaskSubject, config.Durable, config.EnsureStream = "", "", "", false
	if policy.Site != "" && !localityLabel.MatchString(policy.Site) {
		return nil, fmt.Errorf("site %q is not a locality label (1..64 of [A-Za-z0-9._:-], from a letter or digit)", policy.Site)
	}
	return &ActionConnector{config: config, policy: policy, tasks: tasks, registry: orchestratorRegistry,
		waiters: map[string]actionWaiter{}, changes: make(chan struct{}, 1)}, nil
}

func (a *ActionConnector) signalCapacity() {
	select {
	case a.changes <- struct{}{}:
	default:
	}
}

func (a *ActionConnector) AttachRunConnector(run *RunConnector) {
	a.run = run
	run.capacityChanged = a.signalCapacity
	run.sharedSeats = a.sharedAccepted.Load
	run.reachabilityAccepted = a.reachabilityAccepted.Load
	run.relaysAccepted = a.relaysAccepted.Load
	run.crossAccepted = a.crossAccepted.Load
}

func (a *ActionConnector) Run(ctx context.Context) error {
	if a.run == nil {
		return errors.New("action session requires a DRUN run connector; legacy action execution was removed")
	}
	backoff := time.Second
	for {
		started := time.Now()
		err := a.runSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		log.Printf("action session ended: %v; opening it again in %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

func (a *ActionConnector) runSession(ctx context.Context) error {
	connection, err := session.ConnectNATS(a.config)
	if err != nil {
		return err
	}
	defer connection.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inbound := make(chan *nats.Msg, 256)
	subscription, err := connection.Conn().Subscribe(a.subject("runtime", "*"), func(message *nats.Msg) {
		a.receive(message, inbound)
	})
	if err != nil {
		return err
	}
	defer subscription.Unsubscribe()
	a.mu.Lock()
	a.conn = connection.Conn()
	a.legacyCapability, a.legacyAt = false, time.Time{}
	a.headsOff, a.headsOffAt = false, time.Time{}
	a.reachabilityOff, a.reachabilityOffAt = false, time.Time{}
	a.reverseOff, a.reverseOffAt = false, time.Time{}
	a.relayOff, a.relayOffAt = false, time.Time{}
	a.relaysAccepted.Store(false)
	a.crossOff, a.crossOffAt = false, time.Time{}
	a.crossAccepted.Store(false)
	a.spreadOff, a.spreadOffAt = false, time.Time{}
	a.reservedOff, a.reservedOffAt = false, time.Time{}
	a.grantOff, a.grantOffAt = false, time.Time{}
	a.modelsGrantOff, a.modelsGrantOffAt = false, time.Time{}
	a.acceptedLogged = ""
	a.mu.Unlock()
	a.sharedAccepted.Store(false)
	a.reachabilityAccepted.Store(false)
	if a.run != nil {
		go a.run.serve(ctx, connection.Conn())
	}
	go a.runHeartbeat(ctx)
	check := time.NewTicker(5 * time.Second)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-check.C:
			if connection.Conn().IsClosed() {
				return errors.New("action session connection closed")
			}
		case message := <-inbound:
			a.handle(ctx, message)
		}
	}
}

func (a *ActionConnector) runHeartbeat(ctx context.Context) {
	ticker := time.NewTicker(actionHeartbeatInterval)
	defer ticker.Stop()
	for {
		sent := time.Now()
		if err := a.publishCapability(ctx); err != nil && ctx.Err() == nil {
			log.Printf("publish action capability: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.changes:
			if wait := capabilityReportGap - time.Since(sent); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
	}
}

func (a *ActionConnector) subject(direction, messageType string) string {
	return fmt.Sprintf("%s.%s.%s.%s.%s", actionrun.OrchestratorSubjectPrefix, a.config.Environment, direction,
		strings.ToLower(strings.TrimSpace(a.config.Hotkey)), messageType)
}

func (a *ActionConnector) receive(message *nats.Msg, inbound chan<- *nats.Msg) {
	messageType := message.Subject[strings.LastIndex(message.Subject, ".")+1:]
	if !strings.HasSuffix(messageType, "_ack") {
		select {
		case inbound <- message:
		default:
			log.Printf("drop action-run %s: queue full", messageType)
		}
		return
	}
	value, err := actionrun.Decode(message.Subject, message.Data, actionrun.DecodeOptions{Direction: "runtime"})
	if err != nil {
		log.Printf("ignore unreadable action-run %s: %v", messageType, err)
		return
	}
	encoded, _ := json.Marshal(value)
	var ack actionrun.AckHeader
	_ = json.Unmarshal(encoded, &ack)
	if ack.AckedMessageID == nil {
		log.Printf("action-run %s refused an unreadable message: %v", messageType, ack.Error)
		if messageType == "action_capability_ack" {

			a.mu.Lock()
			if (!a.legacyAt.IsZero() && time.Since(a.legacyAt) < actionResendInterval) ||
				(!a.headsOffAt.IsZero() && time.Since(a.headsOffAt) < actionResendInterval) ||
				(!a.reachabilityOffAt.IsZero() && time.Since(a.reachabilityOffAt) < actionResendInterval) ||
				(!a.reverseOffAt.IsZero() && time.Since(a.reverseOffAt) < actionResendInterval) ||
				(!a.relayOffAt.IsZero() && time.Since(a.relayOffAt) < actionResendInterval) ||
				(!a.crossOffAt.IsZero() && time.Since(a.crossOffAt) < actionResendInterval) ||
				(!a.spreadOffAt.IsZero() && time.Since(a.spreadOffAt) < actionResendInterval) ||
				(!a.reservedOffAt.IsZero() && time.Since(a.reservedOffAt) < actionResendInterval) ||
				(!a.grantOffAt.IsZero() && time.Since(a.grantOffAt) < actionResendInterval) ||
				(!a.modelsGrantOffAt.IsZero() && time.Since(a.modelsGrantOffAt) < actionResendInterval) {
				a.mu.Unlock()
				return
			}
			for _, waiter := range a.waiters {
				if waiter.ackType == messageType {
					select {
					case waiter.acks <- value:
					default:
					}
				}
			}
			a.mu.Unlock()
		}
		return
	}
	a.mu.Lock()
	waiter, ok := a.waiters[*ack.AckedMessageID]
	a.mu.Unlock()
	if ok && waiter.ackType == messageType {
		select {
		case waiter.acks <- value:
		default:
		}
	}
}

func (a *ActionConnector) handle(ctx context.Context, message *nats.Msg) {
	messageType := message.Subject[strings.LastIndex(message.Subject, ".")+1:]
	value, err := actionrun.Decode(message.Subject, message.Data, actionrun.DecodeOptions{Direction: "runtime"})
	if err != nil {
		log.Printf("refuse action-run %s: %v", messageType, err)
		a.refuseUnreadable(messageType)
		return
	}
	switch typed := value.(type) {
	case *actionrun.ActionOffer:

		go a.rejectOffer(ctx, typed)
	case *actionrun.ActionStart:
		a.reply("action_start_ack", refuseStart(typed))
	case *actionrun.ActionCancel:
		a.reply("action_cancel_ack", a.handleCancel(ctx, typed))
	case *actionrun.ActionReconcile:
		go a.handleReconcile(ctx, typed)
	case *actionrun.ActionMembership:

		a.reply("action_membership_ack", actionrun.ActionMembershipAck{AckHeader: refusedAck("action_membership_ack", &typed.MessageID, "run_not_found"),
			RunID: &typed.RunID, MembershipEpoch: &typed.MembershipEpoch, DeliveredAttemptIDs: []string{}})
	case *actionrun.ActionCheckpoint:

		a.reply("action_checkpoint_ack", actionrun.ActionCheckpointAck{AckHeader: refusedAck("action_checkpoint_ack", &typed.MessageID, "attempt_unknown"),
			RunID: &typed.RunID, AttemptID: &typed.AttemptID, CheckpointID: &typed.CheckpointID})
	}
}

func (a *ActionConnector) refuseUnreadable(messageType string) {
	ackType := messageType + "_ack"
	var ack any
	switch messageType {
	case "action_start":
		ack = actionrun.ActionStartAck{AckHeader: refusedAck("action_start_ack", nil, "invalid_payload"), Attempts: []actionrun.StartAckAttempt{}}
	case "action_cancel":
		ack = actionrun.ActionCancelAck{AckHeader: refusedAck("action_cancel_ack", nil, "invalid_payload"), Attempts: []actionrun.CancelOutcome{}}
	case "action_membership":
		ack = actionrun.ActionMembershipAck{AckHeader: refusedAck("action_membership_ack", nil, "invalid_payload"), DeliveredAttemptIDs: []string{}}
	case "action_checkpoint":
		ack = actionrun.ActionCheckpointAck{AckHeader: refusedAck("action_checkpoint_ack", nil, "invalid_payload")}
	default:
		return
	}
	a.reply(ackType, ack)
}
